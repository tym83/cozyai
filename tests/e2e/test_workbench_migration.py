import contextlib
import importlib.util
import io
import pathlib
import subprocess
import types
import unittest
from unittest.mock import Mock, patch

PATH = pathlib.Path(__file__).resolve().parents[2] / "charts/cozyai-workbench/files/mlflow-migrate.py"
SPEC = importlib.util.spec_from_file_location("mlflow_migrate", PATH)
migration = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(migration)
URI = "postgresql://fixture:never-log-this@db/fixture?sslmode=verify-full"
RUNTIME_URI = URI.replace('fixture:never-log-this@', 'runtime:never-log-runtime@')


class MigrationTests(unittest.TestCase):
    def engine(self):
        connection = Mock()
        connection.execute.return_value.scalar.return_value = True
        engine = Mock()
        engine.connect.return_value.__enter__ = Mock(return_value=connection)
        engine.connect.return_value.__exit__ = Mock(return_value=False)
        listeners = []
        def register(*_args):
            def save(callback):
                listeners.append(callback)
                return callback
            return save
        sql = types.SimpleNamespace(create_engine=Mock(return_value=engine), text=lambda value: value,
                                    pool=types.SimpleNamespace(NullPool=object()),
                                    event=types.SimpleNamespace(listens_for=register))
        return sql, engine, connection, listeners

    def test_lock_and_upgrade_use_one_non_reconnecting_session(self):
        sql, engine, connection, listeners = self.engine()
        def upgrade(actual, versions):
            self.assertIs(actual, connection)
            self.assertEqual(versions, pathlib.Path('/reviewed/versions'))
            engine.connect.return_value.__exit__.assert_not_called()
            self.assertEqual(connection.commit.call_count, 2)
            listeners[0](None, None, None, None)
            with self.assertRaises(RuntimeError): listeners[0](None, None, None, None)
        with patch.dict('sys.modules', {'sqlalchemy': sql}), patch.dict('os.environ', {'MLFLOW_BACKEND_STORE_URI': URI, 'MLFLOW_RUNTIME_STORE_URI': RUNTIME_URI}), \
                patch.object(migration, 'migration_versions', return_value=pathlib.Path('/reviewed/versions')), \
                patch.object(migration, 'initialize'), \
                patch.object(migration, 'verify_runtime') as runtime, \
                patch.object(migration, 'upgrade', side_effect=upgrade) as run, patch.object(migration.signal, 'alarm') as alarm:
            migration.migrate()
        run.assert_called_once()
        self.assertEqual([call.args for call in runtime.call_args_list], [(RUNTIME_URI,), (RUNTIME_URI, 'f4a9b2c7d1e6')])
        self.assertEqual(connection.execute.call_args_list[0].args[0], 'SELECT pg_try_advisory_lock(721843091)')
        engine.connect.assert_called_once()
        engine.dispose.assert_called_once()
        alarm.assert_called_once_with(180)
        args = sql.create_engine.call_args.kwargs
        self.assertIs(args['poolclass'], sql.pool.NullPool)
        self.assertTrue(args['hide_parameters'])
        self.assertEqual(args['connect_args']['connect_timeout'], 10)
        self.assertEqual(args['connect_args']['tcp_user_timeout'], 20000)

    def test_lock_timeout_never_runs_upgrade(self):
        sql, engine, connection, _ = self.engine()
        connection.execute.return_value.scalar.return_value = False
        with patch.dict('sys.modules', {'sqlalchemy': sql}), patch.dict('os.environ', {'MLFLOW_BACKEND_STORE_URI': URI, 'MLFLOW_RUNTIME_STORE_URI': RUNTIME_URI}), \
                patch.object(migration, 'migration_versions'), \
                patch.object(migration, 'verify_runtime'), \
                patch.object(migration.time, 'monotonic', side_effect=[0, 180]), patch.object(migration, 'upgrade') as run:
            with self.assertRaises(TimeoutError): migration.migrate()
        run.assert_not_called()
        engine.dispose.assert_called_once()

    def test_tls_and_duplicate_options_fail_before_connect(self):
        for uri in (URI.replace('verify-full', 'require'), URI + '&sslmode=disable', URI + '&sslmode=', URI + '&host=elsewhere', URI + '&options=unsafe', 'sqlite:///fixture', 'postgresql:///fixture?sslmode=verify-full'):
            sql, _, _, _ = self.engine()
            with patch.dict('sys.modules', {'sqlalchemy': sql}), patch.dict('os.environ', {'MLFLOW_BACKEND_STORE_URI': uri, 'MLFLOW_RUNTIME_STORE_URI': RUNTIME_URI}), \
                    patch.object(migration, 'migration_versions'):
                with self.assertRaises(ValueError): migration.migrate()
            sql.create_engine.assert_not_called()

    def test_database_substitution_or_shared_role_fails_before_connect(self):
        for runtime_uri in (URI, RUNTIME_URI.replace('@db/', '@elsewhere/'), RUNTIME_URI.replace('/fixture?', '/other?'),
                            RUNTIME_URI.replace('verify-full', 'require'), RUNTIME_URI + '&user=fixture'):
            sql, _, _, _ = self.engine()
            with patch.dict('sys.modules', {'sqlalchemy': sql}), \
                    patch.dict('os.environ', {'MLFLOW_BACKEND_STORE_URI': URI, 'MLFLOW_RUNTIME_STORE_URI': runtime_uri}), \
                    patch.object(migration, 'migration_versions'):
                with self.assertRaises(ValueError): migration.migrate()
            sql.create_engine.assert_not_called()

    def test_parent_bounds_child_without_uri_in_arguments(self):
        with patch.object(migration.sys, 'argv', ['migration.py']), patch.object(migration.subprocess, 'run') as run, \
                patch.object(migration.signal, 'signal'), patch.object(migration.signal, 'alarm'):
            self.assertEqual(migration.main(), 0)
        args, options = run.call_args
        self.assertEqual(args[0], [migration.sys.executable, str(PATH), '--upgrade'])
        self.assertEqual(options, dict(check=True, timeout=370, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL))

    def test_all_failure_diagnostics_are_sanitized(self):
        for error in (RuntimeError(URI), subprocess.CalledProcessError(1, ['migration', URI]), subprocess.TimeoutExpired(['migration', URI], 370)):
            output = io.StringIO()
            with patch.object(migration.subprocess, 'run', side_effect=error), patch.object(migration.sys, 'argv', ['migration.py']), \
                    patch.object(migration.signal, 'signal'), patch.object(migration.signal, 'alarm') as alarm, contextlib.redirect_stderr(output):
                self.assertEqual(migration.main(), 1)
            self.assertEqual(output.getvalue(), 'MLflow database migration failed\n')
            self.assertEqual([call.args[0] for call in alarm.call_args_list], [380, 0])

    def test_unreviewed_mlflow_version_fails_closed(self):
        with patch.dict('sys.modules', {'mlflow': types.SimpleNamespace(__version__='3.7.0')}):
            with self.assertRaises(ValueError): migration.migration_versions()

    def test_unreviewed_migration_dependency_fails_closed(self):
        for rejected in ('SQLAlchemy', 'alembic'):
            versions = {'SQLAlchemy': '2.0.44', 'alembic': '1.20.1', rejected: '0.0.0'}
            with patch.dict('sys.modules', {'mlflow': types.SimpleNamespace(__version__='3.18.0')}), \
                    patch.object(migration.importlib.metadata, 'version', side_effect=versions.__getitem__):
                with self.assertRaises(ValueError): migration.migration_versions()


if __name__ == '__main__':
    unittest.main()
