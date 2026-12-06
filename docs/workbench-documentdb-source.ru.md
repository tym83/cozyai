# Подготовка исходников DocumentDB без PostGIS

LibreChat требуется Mongo wire хранилище с работающими транзакциями. Кандидат для
workbench — DocumentDB 1.2-0 (MIT) с исключённой геопространственной зависимостью
установки. Это контролируемое преобразование исходников, **не** разрешение
развёртывать штатный пакет с PostGIS и не готовый production-образ или интеграция
LibreChat.

`images/workbench-documentdb/prepare.py` принимает только архив commit
`965b6e7ad1c49aefb983a412a3fea0ff637cd7f1` с SHA-256
`5257602e6f98043c099c5226a082ab502ed78b6c275410848e7795d6668a28ab`.
До публикации дерева проверяет отдельные хеши MIT-лицензии, control-файла и трёх
SQL-файлов пространственных индексов. Удаляет только `postgis` из списка зависимостей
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
