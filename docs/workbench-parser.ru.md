# Изолированный разбор документов

Parser — недоверенный этап конвейера ingestion. У него нет credentials источника,
ACL, токенов embeddings или ключей записи Qdrant. S3 ingestion и долговечное планирование
реализованы вместе с проверкой прогресса источников. Остальные коннекторы ещё не
завершены; неподдерживаемые approvals отклоняются.

Worker использует Docling Slim 2.156.0 с закреплёнными версиями и хэшами Python-
зависимостей. Поддержаны PDF, DOCX, HTML, Markdown. PDF разбирается через native
text pipeline: **без OCR, модели layout и восстановления структуры таблиц**.
Пустые документы и сканы без текста отклоняются. Веса моделей не загружаются,
удалённый inference не используется. См. [offline-конфигурацию Docling](https://docling-project.github.io/docling/faq/)
и [API закреплённой версии](https://github.com/docling-project/docling/blob/v2.156.0/docling/document_converter.py).

## Сессии, создаваемые контроллером

В broker mode контроллер создаёт один Pod `session` до публикации reservation.
Worker получает только GET и exec этого Pod, а также чтение объектов изоляции.
Создание, изменение, удаление и перечисление Pod, создание Job запрещены.
Контроллер задаёт образ по digest, gVisor/Kata, отсутствие credentials/сети,
лимиты 2 CPU/1 GiB и время жизни Pod 300 секунд. Одновременно доступны два слота.
Версия template digest обеспечивает отзыв прежних разрешений.

Основной процесс Pod ожидает без вывода документа в логи. Worker передаёт input,
запускает `/worker.py` и читает output через приватные exec-потоки. Тайм-аут
дочернего parser — 120 секунд, exec — 180, всей операции — 240. Перед каждым exec
проверяются UID namespace/Pod, спецификация Pod и изоляция. Подмена UID или новая
разрешающая egress-политика между этапами блокирует продолжение. Input доступен
на запись для staging внутри этой песочницы; parser проверяет ожидаемый digest.
Очистку по finalizer reservation выполняет контроллер.

Описанный ниже прямой путь через Job сохранён для доверенного инструментария
провайдера. В broker mode у worker нет таких полномочий. Развёртывание worker, постоянный spool и health описаны в
[контракте ingestion](workbench-ingestion.ru.md).

## Граница доверия

Доверенный коннектор получает снимок файла и эффективные права источника,
вычисляет SHA-256 и записывает один файл в отдельный зашифрованный input PVC.
`Runner.Prepare` создаёт отдельный namespace для каждой попытки, deny-all
NetworkPolicy, ServiceAccount без credentials и input/output PVC в AppCluster
организации. ComputePlane и управляющий кластер не допускаются. Обязателен
RuntimeClass с handler `runsc`, `kata` или `kata-*`. Провайдер должен проверить
фактическую работу sandbox runtime, шифрующего StorageClass и CNI.

После завершения и размонтирования staging pod `Runner.Start` проверяет изоляцию
и создаёт неизменяемый Job. Вторая NetworkPolicy приводит к отказу: политики
Kubernetes складываются, поэтому дополнительная политика могла бы открыть сеть.
DNS, service links, токены, Secret, init containers и удалённые модели отсутствуют.
Root filesystem доступен только для чтения, capabilities удалены, UID/GID 65532,
seccomp RuntimeDefault. Лимиты: 2 CPU, 1 GiB RAM, Job — 180 секунд, группа процессов
worker — 120 секунд. Запись в такие namespace должна быть доступна только
доверенному оркестратору; admission не должен добавлять sidecar, credentials или
разрешающие сетевые политики. Проверка объектов не заменяет стендовую проверку
CNI/runtime.

`/input/source.<format>` — обычный файл 1 байт–16 MiB, без symlink/hardlink,
с ожидаемым digest. DOCX: максимум 1024 записи архива, 64 MiB распакованного
содержимого, 16 MiB на запись, степень сжатия до 100:1. Запрещены обход пути,
дубли имён, шифрованные записи, symlink и VBA. PDF ограничен 200 страницами.
Консервативные лимиты могут отклонять корректные большие документы.

`/output/result.json` содержит только `schema: 1`, `attempt`, `input_sha256`,
`text` (до 4 MiB UTF-8). Публикация атомарна, существующий результат не заменяется.
В stdout попадает только `{"parsed":true|false}`. Вывод дочернего процесса,
нативных библиотек и исключений подавляется. Оба PVC требуют шифрования и контроля
доступа: отсутствие содержимого в логах не шифрует файл результата.

Оркестратор вызывает `Runner.Result` только после JobComplete, передавая свежие
ACL, полученные независимо от parser. Результат незавершённого/ошибочного Job
не читается. Неизвестные поля, включая ACL, неверная попытка/digest/schema,
слишком большой текст, устаревшие/будущие ACL и лишний JSON отклоняются.
Временная метка прав не обновляется разбором. Полученный `rag.Document` можно
передать в `rag.Ingest`; parser не получает полномочий на embeddings или индекс.
До индексации коннектор обязан перепроверить текущую версию файла и права.
Совпадение digest связывает попытку со снимком, но не доказывает корректность
текста недоверенного parser.

После чтения, ошибки или отмены вызывается `Runner.Cleanup`: удаляется только
namespace данной попытки по проверенным UID/resourceVersion. Удаление RuntimeClass
не мешает очистке. Namespace организации не затрагивается. Для повторной попытки
нужен новый ID и новые PVC. Долговечное планирование повторов/очистки и
криптографическое уничтожение данных организации остаются отдельной работой.

## Просматриваемые манифесты

`workbench-parser-plan --config attempt.json --phase prepare` выводит namespace,
политику, ServiceAccount и PVC. После применения, записи `source.<format>` и
размонтирования staging writer команда с `--phase run` выводит Job. Поля JSON:
`tenant`, `knowledgeUID`, `attempt`, `image` (обязательный SHA-256 digest),
`runtimeClass`, `encryptedStorageClass`, `format`, `inputSHA256` (64 hex-символа).
Пример и команды приведены в [английской версии](workbench-parser.md).

Манифесты применяются только в разрешённом AppCluster организации. CLI только
рендерит объекты, не выполняя live-проверки Runner. Автоматические коннекторы
должны использовать Runner, а не применять сохранённый непроверенный Job.
В JSON нет ACL и credentials. Parser и обычный пользователь чата не должны иметь
полномочий создания/удаления этих ресурсов. Утилита не является upload API.

## Проверки и поставка

На Mac — только стандартная библиотека Python и fake Kubernetes clients.
CI собирает контейнер и запускает реальный Docling с `--network=none`, rootfs RO,
без capabilities, с лимитами памяти/CPU/PIDs. Проверяются Unicode, несовпадение
digest, неизменяемость результата, отсутствие содержимого в логах и 100 исходящих
соединений с 0 успехов. Это не проверка CNI или gVisor/Kata на стенде.

Образ пока не добавлен в автоматическую публикацию релиза: необходимы SBOM,
пофайловая проверка лицензий и проверки архитектур/runtime. В частности, metadata
нового NumPy указывает CC0 для части включённых материалов вместе с лицензиями
ПО; это необходимо согласовать с правилом OSI-only до выпуска. Успешная сборка
не означает одобрения состава зависимостей. Python lock закрепляет версии и хэши;
команда обновления указана в его заголовке.

### Драйвер AppCluster-стенда

`tests/e2e/workbench_parser.go` проверяет реальные CNI и sandbox runtime:

```sh
GOFLAGS=-p=2 nice -n 10 go run ./cmd/workbench-e2e --fixture-digest
GOFLAGS=-p=2 nice -n 10 go run ./cmd/workbench-e2e \
  --kubeconfig /secure/management.kubeconfig --context approved-management \
  --config /secure/parser-stand.json
```

JSON содержит `parser` (Config выше: напечатанный fixture digest, `format: md`,
новый ID попытки, tenant с префиксом `tenant-workbench-e2e-`) и `targets`:
1–8 объектов `{ "ip": "...", "port": 443 }`. Нужны согласованные доступные
TCP-адреса gateway/источников/DNS; URL, loopback, multicast и unspecified запрещены.
Драйвер сам разрешает AppCluster через kubeconfig организации на management и
не принимает существующий namespace попытки. Загружается только встроенный
открытый англо-русско-казахский fixture, не пользовательские файлы.

Сначала временное разрешение применяется только к публичному baseline probe:
нужны **100 успешных TCP-соединений до и 100 после окна отказов** из того же образа/runtime. После удаления
исключения новый sandbox pod должен получить **100 отказов**. Затем драйвер
записывает fixture, запускает настоящий parser Job, проверяет Unicode и метаданные
без вывода текста, удаляет namespace. Успех выдаётся только после подтверждённого
удаления namespace за 60 с; parser Job ограничен 185 с с запасом на завершение.
При ошибке выполняется попытка очистки собственного namespace и возвращается
ненулевой код. Kubeconfig, context и разрешённый fixture задаются явно.
На реальном стенде драйвер пока не запускался.

### Ограниченный доступ к staging

`parser.AccessGrant` — RBAC-примитив доверенного provisioner. Он проверяет API UID,
владение и live isolation уже подготовленного отдельного namespace, затем
создаёт в нём Role и RoleBinding для заданного service account worker организации.
Чужие или изменённые RBAC-объекты отклоняются. Изменения permissions/subjects
при admission сравниваются с неизменённым планом. Если проверка после выдачи
доступа не проходит, удаляется только точная UID/resourceVersion binding через
отдельный cleanup context на пять секунд. Отзыв сохраняет данные namespace.

Role разрешает создание parser Jobs/transfer Pods, чтение Job `parse`,
get/delete/exec для `stage` и `result`, чтение подготовленных PVC, parser service
account и NetworkPolicies. Нет прав на Secrets, RBAC, namespaces, Pod logs/list,
изменение policies или cluster-wide доступ. Runner использует готовые isolation
ресурсы без права create на них.

Provisioner теперь работает через KnowledgeReconciler с его существующим
доверенным подключением к AppCluster. Deployment worker, admission создателей
запросов и health/status ещё нужны. Cluster-wide Pod/exec права worker не заменяют
эти границы.

Передачу input/output через exec теперь предваряет проверка live isolation как
до создания transfer Pod, так и непосредственно перед потоком байтов. Добавленная
при admission Pod разрешающая egress policy блокирует передачу. Проверки дополняют
сетевую изоляцию, но не делают изменения policies администратором атомарными
с уже выполняющимся потоком.

### Lease reservations под управлением контроллера

При `parserBroker: true` ingestion запрашивает один из двух фиксированных Lease
слотов в namespace организации. Lease содержит UUID попытки, digest provider
parser template и фиксированные 600 секунд. Формат документа, fingerprint,
source path, содержимое и credentials в Lease не попадают. Namespace, образ,
storage и worker service account выводятся из provider configuration. Время
создания берётся из Kubernetes API. Новый экземпляр запроса не принимает старый
namespace во владение.

Контроллер добавляет finalizer до provisioning, проверяет gVisor/Kata и isolation,
создаёт staging grant и отдельно выдаёт GET только конкретного namespace и
настроенного RuntimeClass через RBAC с resourceNames. Затем публикует API UID
namespace. Worker проверяет UID запроса/namespace и finalizer перед использованием.
Worker не создаёт namespaces или RBAC. Для включённого ingestion контроллер
выполняет reconcile каждые пять секунд. Получение и освобождение reservation
ограничены 60 секундами каждое.

Удаление, истечение или отзыв запроса отзывают оба grants и удаляют только owned
namespace с UID/resourceVersion preconditions. Finalizer Lease снимается только
после следующего API-чтения, подтвердившего отсутствие namespace. Ошибки API,
чужое владение и новый UID блокируют операцию. Смена template, suspension/deletion
базы и отзыв provider configuration запускают cleanup; отозванная конфигурация
не нужна для завершения уже принадлежащего запросу cleanup. Namespace-listing
reaper worker отключён в broker mode; контроллер удаляет брошенные reservations
через десять минут, тогда как lease попытки в очереди ограничен пятью минутами.

Unit-тесты покрывают полный путь reservation/staging/result/cleanup, expiry,
смену конфигурации, чужой namespace, повторное использование слота и отмену.
`COZYAI_WORKBENCH_ENVTEST=1 go test -run TestParserAccessEnvtest -v
./internal/workbench/parser` проверяет реальную Kubernetes authorization до/после
grants и после отзыва. Запускать только в CI или разрешённом builder pod. Это
не проверка CNI, выполнения gVisor/Kata или namespace-controller cleanup:
для них по-прежнему нужен live stand driver.

Контроллер теперь устанавливает admission до обработки reservation.
ValidatingAdmissionPolicy/Binding с failurePolicy=Fail допускает CREATE только
от заданного worker и только для двух выделенных имён. UPDATE разрешён только
контроллеру; его principal определяется через SelfSubjectReview в AppCluster.
Spec, labels и template неизменяемы даже для контроллера; менять можно только
finalizer очистки и UID выделенного namespace. Лишние metadata, ownerReferences
и поля Lease отклоняются. DELETE требует RBAC и не снимает finalizer. Отказ — 403.

Контроллер ждёт проверки текущего поколения политики без предупреждений и
проверяет применение запрета через dry-run CREATE. Наличие Binding и прошедшее
время не считаются подтверждением активации. Чужие политики не присваиваются.
При отзыве конфигурации или удалении CR admission сохраняется до освобождения
обоих слотов; затем Binding и Policy удаляются с проверкой UID/resourceVersion.
Нужны стабильный admission API v1 и актуальная схема Lease (проверено на 1.35).

Envtest проверяет допустимый жизненный цикл, девять запрещённых вариантов запроса,
запрет UPDATE/снятия finalizer для worker и неизменяемость identity для контроллера.
В envtest нет kube-controller-manager: fixture задаёт только status проверки типов;
компиляция CEL, enforcement, dry-run и RBAC выполняются настоящим API-сервером.
Развёртывание worker, его базовый Lease RBAC, постоянный spool
и health реализованы в KnowledgeReconciler.

### Исключение тестовых данных NumPy

Сборка проверяет NumPy 2.5.5 и удаляет только CC0-набор тестовых данных
`numpy/_core/tests/data/umath-validation-set-exp.csv`, сверяя SHA-256
`ad401621bbf278a87dacf7e9da7d19abb00aabf9ef1e981b8332e3025961b1e9`.
Смена версии/хэша или необычный тип файла останавливают сборку. Runtime-файлы и
все лицензии сохраняются; квитанция — `/usr/share/cozyai/numpy-distribution.json`.
Полный набор собственных тестовых данных NumPy не входит в этот runtime-образ.

NumPy v2.5.5 закрепляет Highway `ee36c837129310be19c17c9108c6dc3f6ae06942`.
CC0-заголовок `random-inl.h` используется `hwy/contrib/random/random_test.cc`,
которого нет в runtime-списке Meson NumPy; ссылки splitmix64 относятся к
бенчмаркам/генераторам тестовых данных. Это сужает лицензионную проверку, но
не доказывает полную квалификацию всех wheels, бинарников и image/SBOM.
Автоматическая публикация парсера остаётся отключённой до завершения проверки.
