"""Serialize MLflow upgrades without exposing the database URI in diagnostics."""
import os
import signal
import subprocess
import sys
import time
import urllib.parse


def migrate():
    import sqlalchemy

    uri = os.environ["MLFLOW_BACKEND_STORE_URI"]
    parsed = urllib.parse.urlsplit(uri)
    query = urllib.parse.parse_qs(parsed.query)
    if (parsed.scheme not in ("postgresql", "postgresql+psycopg2") or not parsed.hostname
            or query.get("sslmode") != ["verify-full"]):
        raise ValueError("Cozystack Postgres with sslmode=verify-full is required")
    engine = sqlalchemy.create_engine(uri, hide_parameters=True, connect_args={
        "connect_timeout": 10, "options": "-c statement_timeout=10000",
        "keepalives_idle": 10, "keepalives_interval": 5, "keepalives_count": 3,
        "tcp_user_timeout": 20000})
    try:
        # The session lock stays open while the child CLI uses its own session.
        with engine.connect() as connection:
            deadline = time.monotonic() + 180
            while not connection.execute(sqlalchemy.text("SELECT pg_try_advisory_lock(721843091)")).scalar():
                if time.monotonic() >= deadline:
                    raise TimeoutError("migration lock deadline exceeded")
                time.sleep(2)
            # The CLI's documented URI argument and dependency diagnostics may
            # contain credentials. Never propagate stdout/stderr or exception text.
            subprocess.run(["mlflow", "db", "upgrade", uri], check=True, timeout=180,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    finally:
        engine.dispose()


def expired(_signal, _frame):
    raise TimeoutError("migration deadline exceeded")


def main():
    signal.signal(signal.SIGALRM, expired)
    signal.alarm(380)
    try:
        migrate()
    except Exception:
        print("MLflow database migration failed", file=sys.stderr)
        return 1
    finally:
        signal.alarm(0)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
