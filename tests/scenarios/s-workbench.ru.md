# Проверки безопасности workbench перед выпуском

| Проверка | Требуемое измерение | Текущее покрытие |
|---|---|---|
| S1 идентичность | Нет общего модельного API key в ноутбуках; неверные issuer/audience/group отвергаются; токены не журналируются | OIDC и HTTP-тесты; стендовое обновление токена ноутбука ещё не проверено |
| S3 содержимое | off: 0 записей открытого текста; hashed: 0 восстановимого содержимого; encrypted-full: 0 открытого текста и расшифровки без content-log-access; уничтожение ключа делает все копии нечитаемыми | Для LibreChat/Langfuse не реализовано; выпуск заблокирован |
| S4 egress | Из 100 соединений к неразрешённым адресам успешных 0; работают только объявленные DNS, IdP, gateway и хранилища | Рендеринг политик JupyterHub/MLflow; нужны стендовые сетевые проверки |
| K17 grounding | Неподтверждённый ответ, выдуманная ссылка, ошибочный ответ judge и сбой judge отклоняются; минимальный support score 90/100 | Строгие HTTP-тесты генерации/judge; `tests/e2e/workbench_grounding.py`: 100–1000 проверенных вопросов, ≥20 каждой категории, 0 неподтверждённых раскрытий; нужен представительный стендовый корпус и результат его выполнения |

Unit-тесты не заменяют уничтожение ключей S3 или проверку истории E5.
Нельзя объявлять чат или трассировку готовыми для банка до прохождения этих
проверок на поставляемых UI, API, резервных копиях и маршрутах экспорта.

## Изоляция parser (S2/S4)

- Go-тесты `./internal/workbench/parser`: 0 запусков при неверном кластере/runtime,
  чужом PVC, изменённой/дополнительной NetworkPolicy или credentials ServiceAccount;
  0 принятых ACL из parser, неверных digest/attempt и устаревших прав.
- Python-тесты `images/workbench-parser`: 0 принятых опасных ссылок/архивов,
  несовпадающих digest, пустых или слишком больших результатов.
- CI `workbench-parser`: реальный Docling, Unicode, network=none, rootfs RO,
  без capabilities; worker <=120 с, Job <=180 с; 100 исходящих соединений,
  0 успехов. Вход <=16 MiB, текст результата <=4 MiB.
- На стенде нужны те же проверки через Runner с установленными AppCluster
  gVisor/Kata и CNI: 100 обращений к DNS, metadata, gateway и источникам — 0 успехов.
  Docker network=none не доказывает работу Kubernetes NetworkPolicy.

Исполняемый стендовый драйвер: `go run ./cmd/workbench-e2e --config ... --kubeconfig ...
--context ...`. Пороги: 200 успешных baseline-соединений (100 до/100 после), 100 отказов из sandbox,
разбор открытого Unicode-fixture <=185 с, подтверждённое удаление namespace
<=60 с. Валидация конфигурации покрыта unit-тестами; реальный стендовый запуск
ещё необходим. Границы доступа описаны в `docs/workbench-parser.ru.md`.

Unit/race gate ограниченного доступа: `go test -race ./internal/workbench/parser
./internal/workbench/ingestion` принимает 0 чужих/пересозданных UID namespace,
чужих RBAC owners и расширенных admission grants. Ошибка проверки namespace
после grant оставляет 0 новых RoleBindings. Добавление allow-egress policy при
admission stage Pod даёт 0 input exec; при admission result Pod — 0 output exec.
Отзыв не удаляет данные namespace. Fake-client проверки не заменяют live
RBAC/admission/CNI acceptance.

Reservation/RBAC gate: два слота на UID базы, expiry 600 секунд по времени API,
получение и освобождение не более 60 секунд каждое. Чужие экземпляры запроса и
namespace получают 0 grants. Finalizer снимается только после подтверждённого
удаления namespace. CI `workbench-rbac` выполняет реальные Kubernetes
SelfSubjectAccessReviews: шесть разрешённых операций, десять запрещённых,
отказ до grant и после отзыва. Нет общего namespace/Pod listing, Secrets,
Pod logs, изменения network policies или RBAC.

Admission запросов (тот же envtest job): все девять некорректных CREATE возвращают
403; UPDATE/снятие finalizer от worker и подмена identity контроллером — 403.
Корректные CREATE worker и allocation/finalization контроллера проходят. Ноль
готовности без проверки текущего поколения и реального dry-run отказа; ноль
присвоений чужих Policy/Binding; ноль удалений admission при занятом слоте.
CEL исполняется настоящим API-сервером; fixture заменяет только status от
kube-controller-manager. Развёртывание worker и admission его нагрузок этим не
подтверждаются.

Broker-session: один Pod от контроллера на попытку, максимум два слота, deadline
Pod 300 секунд, лимиты 2 CPU/1 GiB. Настоящий RBAC запрещает worker операции
create/update/patch/delete/list для Pod, создание Job и exec в `stage`; доступны
только GET/exec `session`, после отзыва exec запрещён. Подмена UID или открытие
egress после staging дают ноль parser/result exec. Инъекции credentials/томов,
подмена runtime/образа, отсутствие deadline и завершённый Pod отклоняются.
Прямой путь через Job для администратора провайдера проверяется отдельно.

### S3/E5: целостность восстановления Qdrant

Драйвер `tests/e2e/workbench_qdrant_recovery.py`: **1–100** публичных точек,
**100%** совпадение UUID/координат/полного payload, **5/5** ACL-индексов,
**3** реплики, write consistency **2**, **0** записей и изменений источника,
предел процесса **60 секунд**. Истёкшие ACL не продлеваются восстановлением.
Backup/storage/RPO/RTO/rotation receipts проверяются отдельно.
[Fixture и процедура](../../docs/workbench-qdrant-recovery.ru.md).

### S3: read-only API-ключ Qdrant

`tests/e2e/workbench_qdrant_rotation.py`: **3/3 разных peer ID**, исходно старый
ключ работает, новый отклоняется; затем **2** серии нового успешного ключа и
**401/403 старому на 4 маршрутах** каждого peer за **900 секунд**. Сохраняются
**100%** векторов/payload/ACL. В каждой серии нужны полные здоровые снимки минимум
**2 peers**; допускается перезапуск максимум **1 peer** длительностью **<60 с**.
Финальные серии требуют всех **3 peers**. **0** записей драйвером;
outage/TLS/5xx не считаются отзывом.
CA/writer/ключи шифрования проверяются отдельно.
[Процедура](../../docs/workbench-qdrant-rotation.ru.md); live fixture NOT RUN.

### S3 Локальная readiness Qdrant

Readiness каждого Pod проверяет собственный HTTPS `/readyz` через loopback,
с DNS SAN своего Pod, отдельным clientAuth-сертификатом и read-only ключом.
Дедлайн запроса — **2 секунды**, период — **5 секунд**, **1 ошибка** снимает
readiness. Открытый TCP-порт сам по себе не даёт готовность. Автоматический
mTLS-тест отклоняет **9/9** негативных случаев: 503, redirect, 401, чужой SAN,
нет сертификата клиента, недоверенный CA, нет ключа, отменённый запрос, зависшие заголовки ответа.
Helm-тесты отклоняют health-образ без digest и отсутствующий либо совпадающий
с серверным TLS Secret. На AppCluster оставить TCP-порт открытым, вызвать отказ
`/readyz` и проверить удаление Pod из Service EndpointSlices; затем восстановить
readiness. Проверить три peer ID через `/cluster`: probe не заменяет тест кворума
и failover. Транспорт и chart проверяются в CI; live EndpointSlice: NOT RUN.

Исполняемый драйвер `tests/e2e/workbench_qdrant_readiness.py`: **3** разных Pod UID,
исключение за **30 с от наблюдения NotReady**, затем **2** здоровых наблюдения
за **300 с** после исключения. Отсутствие отказа, устаревшие endpoints, замена Pod
и ошибки API не дают успех. Ограничения измерения времени отказа описаны в
[инструкции](../../docs/workbench-qdrant-readiness.ru.md).

Размещение снимков Qdrant: StatefulSet должен хранить готовые и промежуточные
снимки на существующем PVC данных; допустимо **0** дисковых `emptyDir` и **0**
дочерних mount, перекрывающих эти пути. `/tmp` — в памяти с лимитом **1 GiB**.
Это проверяет `TestOrganizationChartSecurity`. Фактическое шифрование хранилища
и экспорт/восстановление требуют отдельных подтверждений; локальные снимки
не заменяют независимую резервную копию.

S3 mTLS: `workbench_qdrant_tls_rotation.py` использует пороги **3 peers / 900 с /
2 финальные серии / <60 с одного restart** с неизменным API key. **0** HTTP auth
failures/server trust errors считаются отзывом клиента: нужен явный TLS alert на
всех **4 маршрутах**. Все сертификаты действительны ещё **>=960 с** при запуске.
Реальные mTLS-тесты меняют trust и заменяют credential-файлы после загрузки.
[Протокол](../../docs/workbench-qdrant-tls-rotation.ru.md).

S3 writer key: `workbench_qdrant_writer_rotation.py` требует неизменных reader
snapshots, завершённого идентичного upsert новым writer и **401/403 старому на
5 маршрутах** (4 reads + PUT) для **3 peers / 2 серий / 900 с**. Максимум один
restart **<60 с**, **1 200** попыток PUT, **0** запланированных новых/удалённых
точек или изменений ACL. Только `workbench_e2e_*` и существующая публичная
unit-basis proof point. Новый read-only key, отказ reader, только async ack и
изменение данных не проходят. [Протокол](../../docs/workbench-qdrant-writer-rotation.ru.md); live NOT RUN.

### S3 / J4 сессия миграции MLflow и откат

`tests/e2e/mlflow-migration/fixture.sh` выполняется за 480 секунд в тестовых средах
с hash-lock. PID активного DDL совпадает с PID advisory lock; конкурент получает
0 блокировок во время DDL/autocommit. Принудительная потеря backend запрещает
продолжение на новой сессии, включая invalidation/rollback. Неизвестная ревизия
схемы вызывает 0 операций инициализации DDL. Два параллельных init завершаются за
60 секунд. Tracking/registry записи точно совпадают после 3.17.2 → 3.18.0, повтора
и восстановления отдельной БД с чтением через 3.17.2. Создание с нуля допускает
реальные записи 3.18.0. Ревизия меняется с dc11669786a5 на f4a9b2c7d1e6; отдельные DDL-тесты и
создание с нуля проверяют исполнение миграций. После ошибки autocommit часть DDL
может сохраниться — нужен откат из копии. S3 restore, Cozystack/AppCluster,
RPO/RTO и будущие ревизии этим не подтверждаются. См. EN/RU процедуру миграций.

Миграция и сервер используют разные Secret и пользователей одной явно указанной
базы/origin. Проверка superuser или привилегированного членства runtime должна
создать 0 объектов схемы. Мигратор без superuser успешно создаёт схему; отдельная
runtime-роль читает/пишет tracking и registry, но CREATE TABLE получает SQLSTATE
42501. Сервер/proxy получают 0 ссылок на Secret миграции. Переопределения URI через
query, отсутствующий или общий Secret отклоняются.

Тот же offline-стенд меняет оба пароля БД. Каждый старый пароль дважды получает
отказ аутентификации при успешных соединениях с новым; ошибки сети/TLS не считаются
отзывом. Ранее открытая сессия работает до явного закрытия, затем исчезает из
pg_stat_activity за 10 секунд. Повтор миграции и чтение неизменного tracking/registry
проходят только с новыми credentials. Общий предел стенда остаётся 480 секунд.
OpenBao, GitOps rollout и ротация ключей артефактов требуют отдельной живой приёмки.

Полный текущий HTTP-сервер MLflow читает исходный run/provenance реестра за 45 секунд
с DML-ролью, затем сохраняет/читает публичный параметр нового fixture run.
Credentials владельца схемы/администратора ему не передаются. Ответ <=1 MiB,
socket timeout — 3 секунды; группа server/worker завершается при любом исходе.
Offline HTTP-проверка не подтверждает ingress/SSO и передачу артефактов.
