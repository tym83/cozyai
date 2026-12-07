"""Real TLS PostgreSQL tests for same-session Alembic serialization/fencing."""
import concurrent.futures
import importlib.util
import os
import pathlib
import signal
import tempfile
import time
import unittest
from unittest.mock import patch

import sqlalchemy as sa

ROOT = pathlib.Path(__file__).resolve().parents[3]
SPEC = importlib.util.spec_from_file_location('migration', ROOT / 'charts/cozyai-workbench/files/mlflow-migrate.py')
migration = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(migration)

SCRIPT = '''from alembic import op
revision = "fixture_1"
down_revision = None
branch_labels = None
depends_on = None
def upgrade():
    op.execute("CREATE TABLE migration_probe (id integer)")
    op.execute("INSERT INTO migration_probe VALUES (1)")
    op.execute("SELECT pg_sleep(3) /* workbench_migration_hold */")
'''


class SessionTests(unittest.TestCase):
    def setUp(self):
        self.uri = os.environ['MLFLOW_MIGRATION_TEST_URI']
        parsed = sa.engine.make_url(self.uri)
        if parsed.host != '127.0.0.1' or parsed.port != 55449 or parsed.database != 'postgres':
            raise ValueError('private disposable fixture required')
        self.engine = sa.create_engine(self.uri, poolclass=sa.pool.NullPool)
        with self.engine.begin() as c:
            c.execute(sa.text('DROP TABLE IF EXISTS migration_probe, alembic_version'))

    def tearDown(self):
        signal.alarm(0)
        with self.engine.begin() as c:
            c.execute(sa.text('DROP TABLE IF EXISTS migration_probe, alembic_version'))
        self.engine.dispose()

    def observe(self, terminate):
        deadline = time.monotonic() + 10
        with self.engine.connect() as c:
            while time.monotonic() < deadline:
                pid = c.execute(sa.text("SELECT pid FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND state='active' AND query LIKE '%workbench_migration_hold%'")).scalar()
                c.commit()
                if pid is not None:
                    acquired = c.execute(sa.text('SELECT pg_try_advisory_lock(721843091)')).scalar()
                    self.assertFalse(acquired, 'DDL ran without serialization lock')
                    lock_pid = c.execute(sa.text("SELECT pid FROM pg_locks WHERE locktype='advisory' AND objid=721843091 AND granted")).scalar()
                    self.assertEqual(pid, lock_pid, 'lock and DDL used different sessions')
                    if terminate:
                        self.assertTrue(c.execute(sa.text('SELECT pg_terminate_backend(:pid)'), {'pid': pid}).scalar())
                        c.commit()
                    return
                time.sleep(0.05)
        raise AssertionError('migration DDL was not observed')

    def run_case(self, terminate, autocommit=False):
        with tempfile.TemporaryDirectory() as directory:
            script = SCRIPT
            if autocommit:
                script = SCRIPT.replace('    op.execute("SELECT pg_sleep',
                                        '    with op.get_context().autocommit_block():\n        op.execute("SELECT pg_sleep')
            pathlib.Path(directory, 'fixture.py').write_text(script)
            with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
                observed = pool.submit(self.observe, terminate)
                with patch.object(migration, 'migration_versions', return_value=pathlib.Path(directory)), \
                        patch.object(migration, 'initialize'), \
                        patch.object(migration, 'verify_runtime'), \
                        patch.dict(os.environ, {'MLFLOW_BACKEND_STORE_URI': self.uri}):
                    if terminate:
                        with self.assertRaises((sa.exc.DBAPIError, sa.exc.PendingRollbackError, RuntimeError)) as failure:
                            migration.migrate()
                        if isinstance(failure.exception, RuntimeError):
                            self.assertEqual(str(failure.exception), 'migration session cannot reconnect')
                    else:
                        migration.migrate()
                observed.result(timeout=15)
        with self.engine.connect() as c:
            exists = c.execute(sa.text("SELECT to_regclass('migration_probe')")).scalar()
            self.assertEqual(exists is not None, not terminate or autocommit)
            self.assertTrue(c.execute(sa.text('SELECT pg_try_advisory_lock(721843091)')).scalar())
            if not terminate:
                self.assertEqual(c.execute(sa.text('SELECT version_num FROM alembic_version')).scalar(), 'fixture_1')
                self.assertEqual(c.execute(sa.text('SELECT id FROM migration_probe')).scalar(), 1)

    def test_same_session_commit_and_lock_release(self):
        self.run_case(False)

    def test_connection_loss_rolls_back_ddl_and_releases_lock(self):
        self.run_case(True)

    def test_autocommit_keeps_the_same_session_lock(self):
        self.run_case(False, autocommit=True)

    def test_autocommit_failure_requires_backup_not_transaction_rollback(self):
        self.run_case(True, autocommit=True)

    def test_invalidated_connection_cannot_reconnect_after_rollback(self):
        def lose_connection(connection, _versions):
            connection.invalidate()
            connection.rollback()
            connection.execute(sa.text('CREATE TABLE migration_probe (id integer)'))
        with patch.object(migration, 'migration_versions', return_value=pathlib.Path('/unused')), \
                patch.object(migration, 'initialize'), \
                patch.object(migration, 'verify_runtime'), \
                patch.object(migration, 'upgrade', side_effect=lose_connection), \
                patch.dict(os.environ, {'MLFLOW_BACKEND_STORE_URI': self.uri}):
            with self.assertRaisesRegex(sa.exc.StatementError, 'cannot reconnect') as failure:
                migration.migrate()
            self.assertIsInstance(failure.exception.orig, RuntimeError)
        with self.engine.connect() as c:
            self.assertIsNone(c.execute(sa.text("SELECT to_regclass('migration_probe')")).scalar())

    def test_existing_unknown_revision_and_unversioned_tables_are_rejected(self):
        for statements in (("CREATE TABLE migration_probe(id integer)",),
                           ("CREATE TABLE alembic_version(version_num varchar(32))",
                            "INSERT INTO alembic_version VALUES ('unreviewed')")):
            with self.engine.begin() as c:
                c.execute(sa.text('DROP TABLE IF EXISTS migration_probe, alembic_version'))
                for statement in statements:
                    c.execute(sa.text(statement))
            with patch.dict(os.environ, {'MLFLOW_BACKEND_STORE_URI': self.uri}):
                with self.assertRaises(ValueError): migration.migrate()
            with self.engine.connect() as c:
                self.assertIsNone(c.execute(sa.text("SELECT to_regclass('experiments')")).scalar())

    def test_superuser_cannot_be_used_as_runtime(self):
        with self.assertRaisesRegex(ValueError, 'must not own or alter schema'):
            migration.verify_runtime(self.uri)
        owner_uri = self.uri.replace('fixture:public-migration-fixture@', 'mlflow_migrator:public-migrator-fixture@')
        with patch.dict(os.environ, {'MLFLOW_BACKEND_STORE_URI': owner_uri, 'MLFLOW_RUNTIME_STORE_URI': self.uri}):
            with self.assertRaisesRegex(ValueError, 'must not own or alter schema'):
                migration.migrate()
        with self.engine.connect() as c:
            self.assertIsNone(c.execute(sa.text("SELECT to_regclass('experiments')")).scalar())

    def test_noninherited_schema_owner_membership_is_rejected(self):
        with self.engine.begin() as c:
            c.execute(sa.text('CREATE ROLE workbench_e2e_schema_writer'))
            c.execute(sa.text('GRANT CREATE ON SCHEMA public TO workbench_e2e_schema_writer'))
            c.execute(sa.text('ALTER ROLE mlflow_runtime NOINHERIT'))
            c.execute(sa.text('GRANT workbench_e2e_schema_writer TO mlflow_runtime'))
        try:
            with self.engine.connect() as c:
                self.assertFalse(c.execute(sa.text("SELECT has_schema_privilege('mlflow_runtime','public','CREATE')")).scalar())
            with self.assertRaisesRegex(ValueError, 'must not own or alter schema'):
                migration.verify_runtime(os.environ['MLFLOW_RUNTIME_STORE_URI'])
        finally:
            with self.engine.begin() as c:
                c.execute(sa.text('REVOKE workbench_e2e_schema_writer FROM mlflow_runtime'))
                c.execute(sa.text('REVOKE CREATE ON SCHEMA public FROM workbench_e2e_schema_writer'))
                c.execute(sa.text('DROP ROLE workbench_e2e_schema_writer'))
                c.execute(sa.text('ALTER ROLE mlflow_runtime INHERIT'))


if __name__ == '__main__':
    unittest.main(verbosity=2)
