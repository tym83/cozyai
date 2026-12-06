# Проверка образа DocumentDB

`Dockerfile.workbench-documentdb` собирает подготовленные C-расширения DocumentDB
1.2-0 и PostgreSQL-hosted gateway для PostgreSQL 17.12 / Linux amd64. Базы
PostgreSQL и Rust 1.97.0 закреплены OCI index digest. Версия заголовков должна
совпадать с пакетом operand; отсутствие версии завершает сборку ошибкой.
`pg_config` и сервер проверяются на 17.12, Cargo использует upstream lock.
Архив и изменения проверяет [preparer](workbench-documentdb-source.ru.md).

Runtime сохраняет UID 26 CloudNativePG. В него входят C-расширения, gateway library,
source receipt, Cargo.lock, upstream notices и copyright-документы Rust runtime.
Версии runtime-пакетов берутся из build stage, наличие динамических библиотек
проверяется до завершения образа. Компиляторы/Rust, Node и PyMongo остаются только
в build/qualification stages.

`qualification` расширяет этот runtime hash-pinned Node 24.12.0,
PyMongo 4.20.2 / dnspython 2.9.2 и закреплённым Mongoose-контрактом. Шесть файлов
схем/методов/helper/лицензии LibreChat загружаются и проверяются по hash во время сборки.
CI выполняет physical-standby promotion и контракт с **отключённой сетью**,
**2 CPU**, **3 GiB RAM** и лимитом fixture **240 секунд**. Независимый дедлайн
каждого Mongoose-контракта (сообщения и refresh) — **120 секунд**. Порты, синтетические credentials, передача порта
primary и очистка описаны в source runbook. Это локальная runtime-проверка,
а не AppCluster/operator acceptance. Команды для Linux builder/CI — в
[EN-инструкции](workbench-documentdb-image.md); на Mac сборку не запускать.

Образ является кандидатом и **не включён в автоматическую публикацию**.
Сборка не подтверждает полную лицензионную проверку, установку CNPG Cluster,
backup/fencing или зашифрованную историю LibreChat с актуальными ACL. До выпуска
нужны digest/SBOM, соответствие исходникам, лицензионные свидетельства, подписи
и deployment acceptance. SSPL MongoDB, предположение о совместимости FerretDB
и зависимость PostGIS не добавляются.

`notices.py` сохраняет вложенные лицензии/notices, SPDX copyright-строки и хеши.
Отсутствующие notices отклоняются, кроме точно закреплённых дополнений с проверкой
version/license/VCS SHA. В дополнениях различаются upstream license, декларация
лицензии и справочный текст: [пояснение](../images/workbench-documentdb/supplemental-notices/README.ru.md).
Результат явно помечен `notices_not_license_approval`.

Проверка деклараций Cargo принимает только явно рассмотренные выражения из
`licenses.py`. Для OR выбирается доступная разрешительная лицензия; для AND
сохраняются обе обязанности, включая Unicode-3.0. Неизвестные, отсутствующие и
ограничительные декларации блокируют публикацию уведомлений. Inventory содержит
исходную и выбранную лицензии. Проверяются декларации закреплённого Cargo-графа,
а не фактическое лицензирование vendored-кода, системных пакетов и других слоёв.
[Unicode-3.0 одобрена OSI](https://opensource.org/license/unicode-3.0).

Сборка также компилирует и устанавливает extended RUM и обе библиотеки RUM core
из того же проверенного архива. PostgreSQL загружает RUM core при запуске:
проверки только трёх основных библиотек расширений/шлюза недостаточно. CI проверяет
все шесть библиотек и затем запускает реальный сервер.
