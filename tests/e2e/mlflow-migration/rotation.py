"""Exercise password retirement only inside the disposable PostgreSQL fixture."""
import os
import pathlib
import subprocess
import sys
import time

import psycopg2
from psycopg2 import sql
from sqlalchemy.engine import make_url


def connect(uri):
    url = make_url(uri)
    if (url.host != '127.0.0.1' or url.port != 55449 or url.database != 'fresh'
            or url.username not in ('mlflow_migrator', 'mlflow_runtime')):
        raise ValueError('private rotation fixture required')
    return psycopg2.connect(host=url.host, port=url.port, dbname=url.database,
                            user=url.username, password=url.password,
                            connect_timeout=3, **url.query)


def retire(control, uri):
    url = make_url(uri)
    old = connect(uri)
    try:
        with old.cursor() as cursor:
            cursor.execute('SELECT pg_backend_pid()')
            pid = cursor.fetchone()[0]
        replacement = 'public-rotated-fixture-' + url.username
        with control.cursor() as cursor:
            cursor.execute(sql.SQL('ALTER ROLE {} PASSWORD {}').format(
                sql.Identifier(url.username), sql.Literal(replacement)))
        # Password changes alone do not retire authenticated connections.
        with old.cursor() as cursor:
            cursor.execute('SELECT 1')
            assert cursor.fetchone() == (1,)
        updated = url.set(password=replacement).render_as_string(hide_password=False)
        for _ in range(2):
            probe = connect(updated)
            probe.close()
            try:
                probe = connect(uri)
            except psycopg2.OperationalError as error:
                if 'password authentication failed' not in str(error):
                    raise AssertionError('old credential failed for an unrelated reason') from None
            else:
                probe.close()
                raise AssertionError('retired password still authenticates')
        with control.cursor() as cursor:
            cursor.execute('SELECT pg_terminate_backend(%s)', (pid,))
            assert cursor.fetchone() == (True,)
            deadline = time.monotonic() + 10
            while True:
                cursor.execute('SELECT count(*) FROM pg_stat_activity WHERE pid=%s', (pid,))
                if cursor.fetchone() == (0,):
                    break
                if time.monotonic() >= deadline:
                    raise AssertionError('old authenticated session survived retirement')
                time.sleep(0.05)
        return updated
    finally:
        old.close()


def main():
    # These environment values are set by fixture.sh, never inferred from kubeconfig.
    if (os.environ.get('PGHOST') != '127.0.0.1' or os.environ.get('PGPORT') != '55449'
            or os.environ.get('PGUSER') != 'fixture' or os.environ.get('PGSSLMODE') != 'verify-full'):
        raise ValueError('private control connection required')
    control = psycopg2.connect(dbname='fresh', connect_timeout=3)
    control.autocommit = True
    try:
        for name in ('MLFLOW_RUNTIME_STORE_URI', 'MLFLOW_BACKEND_STORE_URI'):
            os.environ[name] = retire(control, os.environ[name])
    finally:
        control.close()
    subprocess.run([sys.executable, 'charts/cozyai-workbench/files/mlflow-migrate.py'], check=True, timeout=60)
    os.environ['MLFLOW_MIGRATION_TEST_URI'] = os.environ['MLFLOW_RUNTIME_STORE_URI']
    subprocess.run([sys.executable, str(pathlib.Path(__file__).with_name('records.py')),
                    'verify', sys.argv[1]], check=True, timeout=30)
    print('Both MLflow passwords retired; old sessions closed; migration and records verified')


if __name__ == '__main__':
    main()
