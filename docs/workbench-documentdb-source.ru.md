# Подготовка исходников DocumentDB и запуск gateway

LibreChat требуется Mongo wire хранилище с работающими транзакциями. Кандидат для
workbench — DocumentDB 1.2-0 (MIT) с исключённой геопространственной зависимостью
установки. Это контролируемое преобразование исходников, **не** разрешение
развёртывать штатный пакет с PostGIS и не готовый production-образ или интеграция
LibreChat.

`images/workbench-documentdb/prepare.py` принимает только архив commit
`965b6e7ad1c49aefb983a412a3fea0ff637cd7f1` с SHA-256
`5257602e6f98043c099c5226a082ab502ed78b6c275410848e7795d6668a28ab`.
До публикации дерева проверяет отдельные хеши MIT-лицензии, control-файла и трёх
SQL-файлов пространственных индексов, а также исходника gateway worker.
Удаляет только `postgis` из списка зависимостей
и заменяет эти SQL-файлы комментариями об исключении. Они определяют два operator
class и восемь изменений operator family. Прочие зависимости, C-код, SQL и
лицензионные уведомления не меняются. Геопространственные операции не входят в
поддерживаемый интерфейс варианта и не эмулируются.

В сборочном окружении с Python 3.12+:

```sh
curl --fail --location --proto '=https' --proto-redir '=https' \
  https://api.github.com/repos/documentdb/documentdb/tarball/965b6e7ad1c49aefb983a412a3fea0ff637cd7f1 \
  --output documentdb-source.tar.gz
python3 images/workbench-documentdb/prepare.py \
  --archive documentdb-source.tar.gz --destination /work/documentdb-source
```

Каталог назначения не должен существовать. Архив ограничен 128 MiB и проверяется
до распаковки. Распаковка с Python `data` filter идёт во временный каталог; все
изменяемые входы проверяются до правок. При отказе конечное дерево не публикуется.
Изменившийся архив требует review, даже если тег/версия прежние. Нельзя менять
хеш только ради успешной сборки. `cozyai-source-receipt.json` явно описывает лишь
подготовку исходников и требует отдельной квалификации runtime/образа.

Собирайте **core и основное расширение из подготовленного дерева**, включая
сгенерированный SQL, против того же PostgreSQL/ICU ABI, что у runtime. Смешивание
Ubuntu extension binary с Debian PostgreSQL уже приводило к отказу запуска из-за
ICU 74/76. В проверенном builder нужны PostgreSQL server headers/PGXS, static
libbson, PCRE2, Intel decimal math и их pkg-config определения. Строгие предупреждения
upstream-компилятора сохраняются. Например, при соответствующем `PG_CONFIG`:

```sh
make -C /work/documentdb-source/pg_documentdb_core -j2 PG_CONFIG="$PG_CONFIG" with_llvm=no
make -C /work/documentdb-source/pg_documentdb -j2 PG_CONFIG="$PG_CONFIG" with_llvm=no
```

Переносите сгенерированные SQL/control и собранные библиотеки в отдельный runtime
с соответствующим PostgreSQL. Сохраняйте все применимые лицензии. Не устанавливайте
поверх штатный `postgresql-*-documentdb`: он вернёт исключённые SQL/зависимость.
В исследовательской сборке использовались PostgreSQL 17.12, ICU 76, libbson 1.30.4,
PCRE2 10.46, Intel decimal 2.0u3; зависимости расширения — pg_cron 1.6.5 и pgvector
0.8.0. Это описание проверенного окружения, а не lock production-образа и не
одобрение всего дерева транзитивных зависимостей.

Для выпуска нужны создание DocumentDB 1.2-0 без PostGIS, настоящие SQL write/rollback,
Mongo wire commit/abort через TLS/SCRAM и [контракт сообщений LibreChat](workbench-documentdb-contract.ru.md).
Native gateway 1.2 поддерживает локальный PostgreSQL через Unix socket trust/peer;
сокет backend должен быть закрыт для остальных workloads. Эти тесты не доказывают
поддержку удалённого Cozystack Postgres с парольной аутентификацией.

Тесты preparer проверяют drift, отсутствие/тип файла, сохранность лицензии, точность
правок, отказ перезаписи, очистку staging и archive traversal. Production packaging,
полная квалификация зависимостей/лицензий, остальные модели LibreChat, параллельная
изоляция, HA/backup и шифрованная история с актуальными ACL требуют отдельной
реализации и приёмки. Source receipt не закрывает эти условия.

Источники: [закреплённый control-файл](https://github.com/documentdb/documentdb/blob/965b6e7ad1c49aefb983a412a3fea0ff637cd7f1/pg_documentdb/documentdb.control),
[MIT-лицензия](https://github.com/documentdb/documentdb/blob/965b6e7ad1c49aefb983a412a3fea0ff637cd7f1/LICENSE),
[контракт подключения gateway](https://github.com/documentdb/documentdb/blob/965b6e7ad1c49aefb983a412a3fea0ff637cd7f1/packaging/gateway/config/gateway.env).

## Запуск gateway worker

Preparer меняет ровно одну декларацию в `pg_documentdb_gw_host/src/bgworker.rs`:
`ConsistentState` → `RecoveryFinished`. Проверяется SHA-256 всего исходного файла;
отсутствующая либо повторная декларация отклоняется до изменения исходников.
Политика записывается в source receipt.

PostgreSQL-hosted Mongo-wire gateway не запускается, пока локальный PostgreSQL
остаётся hot standby. Этот флаг не останавливает worker при последующей смене
состояния и не обеспечивает fencing старого primary. Оператор PostgreSQL обязан
исключить старый writer перед promotion и направлять gateway Service на primary.
Это не защита от split-brain; см.
[семантику PostgreSQL 17](https://www.postgresql.org/docs/17/bgworker.html).

Для сборки нужны закреплённый Rust 1.97 (включая rustfmt для PGRX bindings),
upstream Cargo.lock и PGRX 0.16.0 с заголовками того же PostgreSQL 17. Флаги:
`--locked --lib --no-default-features --features pg17`; upstream default — pg16.
Пути заголовков C-компилятора и Clang bindgen должны быть разделены. Это отдельная
сборка библиотеки; standalone gateway DEB не подтверждает установку hosted-варианта.

Исполняемый локальный Linux fixture — `tests/e2e/documentdb/host_fixture.sh`.
Запускать в изолированном builder от root (PostgreSQL запускается как `nobody`),
никогда на хосте базы данных. Нужны приватный извлечённый runtime PostgreSQL 17
с подготовленными C-расширениями, pg_cron/pgvector и установленной библиотекой
`pg_documentdb_gw_host.so`. Переменные с абсолютными путями и команда
`timeout 240 sh tests/e2e/documentdb/host_fixture.sh` приведены в
[EN-инструкции](workbench-documentdb-source.md). Требуются PyMongo 4.20.2,
Node 24.12.0 и зависимости из закреплённого package-lock.json.

Драйвер проверяет идентичность библиотек, отказывает при занятых fixture-портах,
создаёт временные `/tmp` каталоги и использует только публичные синтетические
данные/пароль. Loopback-порты PostgreSQL — 55439/55441, gateway — 55440/55442.
После десяти отказов соединения с standby (интервал 1 с) primary останавливается;
standby перезапускается на исходном PostgreSQL-порту, затем выполняется promotion
и проверяются данные, транзакции и контракт Mongoose.

Передача порта моделирует одинаковые PostgreSQL-порты в отдельных network namespace
production Pod-ов: pg_cron сохраняет локальный порт в реплицируемых заданиях.
Смена порта без передачи приводит к обращению index jobs на старый порт и
корректному отказу по неизменному дедлайну Mongoose 120 секунд. Драйвер не переписывает
cron jobs. Загружаются только три immutable/hash-checked файла схемы/лицензии
LibreChat; файлы контракта размещаются внутри временного каталога. Оба PostgreSQL
останавливаются при завершении; при hard kill нужна ручная очистка. Этот
контролируемый promotion не заменяет AppCluster/operator failover, нагрузочный
tест и проверку split-brain.

Для offline fixture задайте `WORKBENCH_LIBRECHAT_SCHEMA_DIR`: каталог с тремя
закреплёнными upstream-файлами. Они копируются во временный fixture и повторно
проверяются перед импортом; загрузка не выполняется. Qualification image использует
этот режим с отключённой сетью.
