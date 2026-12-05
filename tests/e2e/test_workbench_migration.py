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


class MigrationTests(unittest.TestCase):
    def engine(self):
        connection = Mock()
        connection.execute.return_value.scalar.return_value = True
        engine = Mock()
        engine.connect.return_value.__enter__ = Mock(return_value=connection)
        engine.connect.return_value.__exit__ = Mock(return_value=False)
        sql = types.SimpleNamespace(create_engine=Mock(return_value=engine), text=lambda value: value)
        return sql, engine, connection

    def test_lock_is_held_and_diagnostics_are_discarded(self):
        sql, engine, connection = self.engine()
        def upgrade(command, **kwargs):
            engine.connect.return_value.__exit__.assert_not_called()
            self.assertEqual(command, ["mlflow", "db", "upgrade", URI])
            self.assertTrue(kwargs["check"])
            self.assertEqual(kwargs["timeout"], 180)
            self.assertEqual(kwargs["stdout"], subprocess.DEVNULL)
            self.assertEqual(kwargs["stderr"], subprocess.DEVNULL)
        with patch.dict("sys.modules", {"sqlalchemy": sql}), patch.dict("os.environ", {"MLFLOW_BACKEND_STORE_URI": URI}), patch.object(migration.subprocess, "run", side_effect=upgrade) as run:
            migration.migrate()
        run.assert_called_once()
        self.assertEqual(connection.execute.call_args.args[0], "SELECT pg_try_advisory_lock(721843091)")
        engine.dispose.assert_called_once()
        args = sql.create_engine.call_args.kwargs
        self.assertTrue(args["hide_parameters"])
        self.assertEqual(args["connect_args"]["connect_timeout"], 10)
        self.assertEqual(args["connect_args"]["tcp_user_timeout"], 20000)

    def test_lock_timeout_never_runs_upgrade(self):
        sql, engine, connection = self.engine()
        connection.execute.return_value.scalar.return_value = False
        with patch.dict("sys.modules", {"sqlalchemy": sql}), patch.dict("os.environ", {"MLFLOW_BACKEND_STORE_URI": URI}), patch.object(migration.time, "monotonic", side_effect=[0, 180]), patch.object(migration.subprocess, "run") as run:
            with self.assertRaises(TimeoutError): migration.migrate()
        run.assert_not_called()
        engine.dispose.assert_called_once()

    def test_tls_and_duplicate_options_fail_before_connect(self):
        for uri in (URI.replace("verify-full", "require"), URI + "&sslmode=disable", "sqlite:///fixture", "postgresql:///fixture?sslmode=verify-full"):
            sql, _, _ = self.engine()
            with patch.dict("sys.modules", {"sqlalchemy": sql}), patch.dict("os.environ", {"MLFLOW_BACKEND_STORE_URI": uri}):
                with self.assertRaises(ValueError): migration.migrate()
            sql.create_engine.assert_not_called()

    def test_all_failure_diagnostics_are_sanitized(self):
        for error in (RuntimeError(URI), subprocess.CalledProcessError(1, ["mlflow", "db", "upgrade", URI]), subprocess.TimeoutExpired(["mlflow", URI], 180)):
            output = io.StringIO()
            with patch.object(migration, "migrate", side_effect=error), patch.object(migration.signal, "signal"), patch.object(migration.signal, "alarm") as alarm, contextlib.redirect_stderr(output):
                self.assertEqual(migration.main(), 1)
            self.assertEqual(output.getvalue(), "MLflow database migration failed\n")
            self.assertEqual([call.args[0] for call in alarm.call_args_list], [380, 0])
