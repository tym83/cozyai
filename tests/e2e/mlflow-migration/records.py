"""Seed/compare public tracking and draft registry records across MLflow versions."""
import json
import os
import pathlib
import sys

import mlflow
import sqlalchemy
from mlflow.entities import Metric, Param, RunStatus, RunTag
from mlflow.entities.model_registry import ModelVersionTag
from mlflow.store.model_registry.sqlalchemy_store import SqlAlchemyStore as Registry
from mlflow.store.tracking.sqlalchemy_store import SqlAlchemyStore as Tracking

mode, receipt = sys.argv[1], pathlib.Path(sys.argv[2])
uri = os.environ['MLFLOW_MIGRATION_TEST_URI']
destination = sqlalchemy.engine.make_url(uri)
if (mode not in ('seed', 'seed-current', 'verify') or destination.host != '127.0.0.1'
        or destination.port != 55449 or destination.database not in ('postgres', 'rollback', 'fresh')):
    raise ValueError('private disposable fixture required')
if mlflow.__version__ not in ('3.17.2', '3.18.0'):
    raise ValueError('pinned fixture version required')
if destination.username == 'mlflow_runtime':
    engine = sqlalchemy.create_engine(uri, poolclass=sqlalchemy.pool.NullPool)
    try:
        try:
            with engine.begin() as connection:
                connection.execute(sqlalchemy.text('CREATE TABLE workbench_e2e_forbidden(id integer)'))
                raise AssertionError('runtime role can alter schema')
        except sqlalchemy.exc.ProgrammingError as error:
            if error.orig.pgcode != '42501': raise
    finally:
        engine.dispose()
tracking = Tracking(uri, 's3://workbench-e2e-migration/artifacts')
registry = Registry(uri)
engine = sqlalchemy.create_engine(uri, poolclass=sqlalchemy.pool.NullPool)
try:
    with engine.connect() as connection:
        expected_head = 'dc11669786a5' if mlflow.__version__ == '3.17.2' else 'f4a9b2c7d1e6'
        if list(connection.execute(sqlalchemy.text('SELECT version_num FROM alembic_version')).scalars()) != [expected_head]:
            raise AssertionError('unexpected qualified schema head')
        inspector = sqlalchemy.inspect(connection)
        tables = set(inspector.get_table_names())
        if mlflow.__version__ == '3.18.0':
            if not {'skills', 'skill_versions', 'skill_aliases', 'issue_categories'} <= tables:
                raise AssertionError('new migration tables missing')
            if not {'last_seen_timestamp', 'last_updated_by', 'metadata'} <= {column['name'] for column in inspector.get_columns('issues')}:
                raise AssertionError('new issue columns missing')
        elif 'skills' in tables:
            raise AssertionError('previous backup unexpectedly contains upgraded schema')
finally:
    engine.dispose()
name = 'workbench-e2e-migration'
if mode in ('seed', 'seed-current'):
    expected_version = '3.17.2' if mode == 'seed' else '3.18.0'
    if mlflow.__version__ != expected_version: raise ValueError('pinned seed version required')
    experiment_id = tracking.create_experiment(name)
    run = tracking.create_run(experiment_id, 'fixture-user', 1700000000000,
                              [RunTag('fixture', 'public')], 'migration-run')
    run_id = run.info.run_id
    tracking.log_metric(run_id, Metric('accuracy', 0.875, 1700000001000, 1))
    tracking.log_param(run_id, Param('batch_size', '8'))
    tracking.update_run_info(run_id, RunStatus.FINISHED, 1700000002000, 'migration-run')
    registry.create_registered_model(name)
    registry.create_model_version(name, 's3://workbench-e2e-migration/public-model', run_id=run_id,
                                  tags=[ModelVersionTag('cozyai.format', 'safetensors')])
else:
    expected = json.loads(receipt.read_text())
    run_id = expected['run_id']
run = tracking.get_run(run_id)
version = registry.get_model_version(name, '1')
experiment = tracking.get_experiment(run.info.experiment_id)
observed = dict(run_id=run_id, status=run.info.status, start=run.info.start_time,
                end=run.info.end_time, artifact_uri=run.info.artifact_uri,
                metrics=run.data.metrics, params=run.data.params, tags=run.data.tags,
                experiment=dict(id=experiment.experiment_id, name=experiment.name,
                                artifact_location=experiment.artifact_location),
                registry=dict(name=version.name, version=version.version, source=version.source,
                              run_id=version.run_id, status=version.status, tags=version.tags))
if mode in ('seed', 'seed-current'):
    receipt.write_text(json.dumps(observed, sort_keys=True) + '\n')
    receipt.chmod(0o600)
elif observed != expected:
    raise AssertionError('migration changed tracking or registry evidence')
print('Public tracking/registry evidence verified with MLflow ' + mlflow.__version__)
