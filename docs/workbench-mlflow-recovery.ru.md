# Свидетельство восстановления MLflow

Read-only драйвер сравнивает один замороженный публичный fixture исходного и
восстановленного MLflow: tracking run с metrics/params/tags, точную числовую версию
реестра с происхождением и байты артефакта через HTTPS API. Выполняются девять GET,
ноль записей; любое различие или превышение общего deadline 60 с означает отказ.
В результате нет credentials или содержимого.
После чтения восстановленной копии источник читается повторно; его изменение
делает сравнение недействительным. Fixture должен оставаться замороженным:
последовательные чтения не являются транзакционным снимком и не обнаруживают
изменения, отменённые между чтениями.

Это проверка результата восстановления. Оператор заранее поднимает отдельную
тестовую организацию/AppCluster, исходную и отдельную восстановленную базу
Cozystack Postgres и бакет, шифрование/KMS, два изолированных MLflow origin с
Keycloak. Нельзя направлять оба origin на один backend. Драйвер этого не доказывает:
к результату нужны Job восстановления, идентификаторы баз/бакетов, timestamp
backup, версия ключа и одобренная заявка. RPO <=300 с и RTO <=3600 с измеряются
полным сценарием K18; длительность этих чтений их не подтверждает.

1. Создать эксперимент `workbench-e2e-*` и завершённый run с минимум одной
   публичной метрикой, параметром и тегом. Использовать стандартный proxy artifact
   URI `mlflow-artifacts:/<experiment-id>/<run-id>/artifacts`. Создать файл и
   зарегистрировать его как артефакт под точным именем `workbench-e2e.txt`:

   ```sh
   python3 tests/e2e/workbench_mlflow_recovery.py --print-fixture > workbench-e2e.txt
   ```

2. Создать числовую версию модели `workbench-e2e-*`, связанную с run, с source и
   минимум одним тегом. Дождаться READY и прекратить изменения fixture. Драйвер
   не создаёт production Model или одобрение.
3. По одобренной эксплуатационной процедуре сделать согласованную копию Postgres
   и бакета, восстановить в отдельное хранилище, развернуть восстановленный MLflow.
   Сохранить структуру артефактов, использовать те же проверенные image/migration.
   Проверить TLS/Keycloak, выдать отдельные краткоживущие токены в файлах 0600.
4. Создать JSON конфигурации 0600 с реальными идентификаторами:

   ```json
   {
     "fixture": "workbench-e2e-recovery",
     "source_url": "https://mlflow-source.example",
     "restored_url": "https://mlflow-restored.example",
     "source_token_file": "/private/source-token",
     "restored_token_file": "/private/restored-token",
     "model": "workbench-e2e-model",
     "version": "1",
     "run_id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
     "artifact_path": "1/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/artifacts/workbench-e2e.txt",
     "ca_file": "/private/corporate-ca.pem"
   }
   ```

   `ca_file` необязателен при системном доверии CA. Нужны разные HTTPS origin без
   userinfo, query и path; env proxy и redirects выключены. Config <=64 KiB,
   токены <=8 KiB, metadata responses <=1 MiB; артефакт точно совпадает с fixture.
   Запустить на POSIX-хосте стенда:

   ```sh
   python3 tests/e2e/workbench_mlflow_recovery.py --config recovery.json
   ```

5. Приложить результат к реальным свидетельствам восстановления. Успех подтверждает
   эквивалентность данных fixture на момент чтения, но не происхождение backup,
   все исторические runs, ACL источника, уничтожение ключей организации, rollback
   миграции или общую доступность. Повторить после одобренной ротации credentials
   базы/S3 и ключа KMS; сохранить отдельные свидетельства ротации. Ошибка сравнения
   не считается успешным отрицательным тестом.

Unit-тесты проверяют изменения метрик/параметров/source/version/run, отсутствие
данных, порчу артефакта, недопустимые и одинаковые origin, слишком большие или
публичные файлы и истечение deadline. Живое восстановление/ротация AppCluster
не запускались: нужен fixture.

Контракты API: [MLflow REST API](https://mlflow.org/docs/latest/api_reference/rest-api.html),
[artifact transport MLflow 3.6.0](https://github.com/mlflow/mlflow/blob/v3.6.0/mlflow/store/artifact/http_artifact_repo.py).
