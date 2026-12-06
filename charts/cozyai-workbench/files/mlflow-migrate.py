"""Run reviewed MLflow migrations on the same non-reconnecting session as their lock."""
import os
import importlib.metadata
import pathlib
import signal
import subprocess
import sys
import tempfile
import time
import urllib.parse

LOCK_ID = 721843091
SUPPORTED_VERSION = "3.6.0"
# The stock MLflow env.py opens another engine connection even when a connection
# is supplied. Use Alembic's public environment contract with the existing session.
ENVIRONMENT = '''from alembic import context
connection = context.config.attributes["connection"]
context.configure(connection=connection, render_as_batch=True)
with context.begin_transaction():
    context.run_migrations()
'''


def migration_versions():
    import mlflow

    if mlflow.__version__ != SUPPORTED_VERSION:
        raise ValueError("unreviewed MLflow migration version")
    for package, expected in (("SQLAlchemy", "2.0.44"), ("alembic", "1.17.2")):
        if importlib.metadata.version(package) != expected:
            raise ValueError("unreviewed migration dependency version")
    versions = pathlib.Path(mlflow.__file__).resolve().parent / "store/db_migrations/versions"
    if not versions.is_dir():
        raise ValueError("MLflow migration scripts missing")
    return versions


def upgrade(connection, versions):
    from alembic import command
    from alembic.config import Config

    with tempfile.TemporaryDirectory(prefix="mlflow-migration-") as directory:
        pathlib.Path(directory, "env.py").write_text(ENVIRONMENT, encoding="utf-8")
        config = Config()
        config.set_main_option("script_location", directory.replace("%", "%%"))
        config.set_main_option("path_separator", "os")
        config.set_main_option("version_locations", str(versions).replace("%", "%%"))
        config.attributes["connection"] = connection
        command.upgrade(config, "heads")


def initialize(connection):
    import sqlalchemy
    from mlflow.store.tracking.dbmodels.initial_models import Base

    tables = set(sqlalchemy.inspect(connection).get_table_names())
    if not tables:
        Base.metadata.create_all(connection)
    elif "alembic_version" in tables:
        revisions = list(connection.execute(sqlalchemy.text("SELECT version_num FROM alembic_version")).scalars())
        # MLflow 3.5.0 and 3.6.0 share this schema revision. Other versions and
        # partially committed upgrades need explicit qualification/restore.
        if revisions != ["bf29a5ff90ea"]:
            raise ValueError("unreviewed existing MLflow schema")
    elif tables != set(Base.metadata.tables):
        raise ValueError("nonempty unversioned database")
    connection.commit()


def migrate():
    import sqlalchemy

    versions = migration_versions()
    uri = os.environ["MLFLOW_BACKEND_STORE_URI"]
    parsed = urllib.parse.urlsplit(uri)
    query = urllib.parse.parse_qs(parsed.query, keep_blank_values=True)
    if (parsed.scheme not in ("postgresql", "postgresql+psycopg2") or not parsed.hostname
            or query.get("sslmode") != ["verify-full"]):
        raise ValueError("Cozystack Postgres with sslmode=verify-full is required")
    engine = sqlalchemy.create_engine(uri, hide_parameters=True, poolclass=sqlalchemy.pool.NullPool,
        connect_args={"connect_timeout": 10, "options": "-c statement_timeout=10000",
                      "keepalives_idle": 10, "keepalives_interval": 5, "keepalives_count": 3,
                      "tcp_user_timeout": 20000})
    connected = False

    @sqlalchemy.event.listens_for(engine, "do_connect")
    def once(_dialect, _record, _args, _kwargs):
        nonlocal connected
        if connected:
            raise RuntimeError("migration session cannot reconnect")
        connected = True

    try:
        with engine.connect() as connection:
            deadline = time.monotonic() + 180
            while not connection.execute(sqlalchemy.text(f"SELECT pg_try_advisory_lock({LOCK_ID})")).scalar():
                if time.monotonic() >= deadline:
                    raise TimeoutError("migration lock deadline exceeded")
                time.sleep(2)
            # Session locks survive commits, including Alembic autocommit blocks.
            connection.commit()
            connection.execute(sqlalchemy.text("SET statement_timeout = 180000"))
            connection.commit()
            signal.alarm(180)
            initialize(connection)
            upgrade(connection, versions)
    finally:
        engine.dispose()


def expired(_signal, _frame):
    raise TimeoutError("migration deadline exceeded")


def main():
    signal.signal(signal.SIGALRM, expired)
    signal.signal(signal.SIGTERM, expired)
    signal.signal(signal.SIGINT, expired)
    signal.alarm(380)
    try:
        if sys.argv[1:] == ["--upgrade"]:
            migrate()
        elif sys.argv[1:]:
            raise ValueError("unexpected migration arguments")
        else:
            # Isolate dependency/SQL diagnostics at the OS descriptor boundary.
            # The database URI stays in the environment, never in process argv.
            subprocess.run([sys.executable, __file__, "--upgrade"], check=True, timeout=370,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except Exception:
        print("MLflow database migration failed", file=sys.stderr)
        return 1
    finally:
        signal.alarm(0)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
