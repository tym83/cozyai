# Workbench организации

Статус: **частичная реализация, не готовый банковский выпуск**. Добавлены
контроллер ноутбуков, сервис поиска и граница экспорта черновых версий MLflow.
Полные коннекторы, reconciliation БЗ, защита истории LibreChat и интеграция
Langfuse ещё не реализованы. Их наличие нельзя предполагать при установке.

## Ноутбуки

`AINotebooks` — namespaced-ресурс `ai.aenix.io/v1alpha1`. Контроллер разрешает
нагрузку через `ClusterResolver` и требует `AppCluster`; ComputePlane и запасной
запуск в управляющем кластере запрещены. В кластере приложений уже должны работать
Flux и управляемый администратором `HelmRepository` в пространстве нагрузки.
Совместимость проверена с JupyterHub 4.3.1.

В spec задаются версия чарта, issuer/client Keycloak, разрешённые группы, TLS,
публичный HTTPS URL gateway, зашифрованный StorageClass и GPU-профили. Профиль
разрешает реальный extended resource GPUClass и его tolerations. Образы hub,
proxy и ноутбуков закреплены SHA-256; фиктивные дайджесты не являются значениями
для установки. Дополнительные scheduler, prepuller и привилегированный init
контейнер блокировки metadata выключены. Общий выход в публичные/частные сети
закрыт; задайте CIDR/порты IdP, gateway, данных и workload API явно. DNS разрешён
только в kube-system.

В workload нужны Secret OIDC с `client-secret` и `crypt-key`, обычный TLS Secret
и при необходимости учётные данные реестра. Keycloak должен отдавать полные,
транзитивно раскрытые группы и access token с аудиторией gateway. Используются
стабильный subject, PKCE, шифрование auth state и обновление перед запуском.
Только access token попадает в `OPENAI_API_KEY`; refresh token остаётся в hub.
Задаются `OPENAI_BASE_URL` и `COZYAI_TENANT`. Для пользователя нескольких
организаций SDK должен явно передавать `X-Tenant`: OpenAI SDK сам эту переменную
не читает. Обновление токена внутри уже работающего ноутбука **не реализовано**;
после истечения нужен повторный вход/запуск. Gateway учитывает вызовы по subject.

По умолчанию простой — 900 секунд, проверка — каждые 60 секунд. Приостановка
удаляет HelmRelease, а не только выключает Flux reconciliation; пользовательские
PVC сохраняются. Шифрование и retention хранилища должны обеспечиваться
провайдером. Финализатор ждёт удаления принадлежащего ресурсу релиза. Ready
требует актуального observedGeneration Flux; UID защищает от захвата чужого
релиза. Это не подтверждает SSO, реальные GPU, шифрование или биллинг: нужен E6.

## MLflow

Чарт `charts/cozyai-workbench` устанавливается в кластер приложений, один раз на
уровень организации. MLflow выключен до задания проверенных образов по дайджестам
и Secret. Предусмотрены две реплики, PDB, распределение по узлам, ограниченные
контейнеры и OIDC sidecar. MLflow слушает только loopback, Service открывает
sidecar; нужна группа организации, TLS upstream проверяется.

Postgres создаётся приложением Cozystack с синхронной репликой и резервными
копиями. Подключение передаётся в app cluster через мост AEP. Secret содержит
`backend-uri` с `sslmode=verify-full`, `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY`; отдельный CA Secret — `ca.crt`. Артефакты:
`s3://<бакет-организации>/mlflow`, endpoint S3 — HTTPS. SQLite, локальное хранение,
MinIO и пароли в values не предусмотрены. Миграции выполняются
в init-контейнерах с advisory session lock Postgres; ожидание блокировки и
миграция ограничены 180 секундами. Реплики выполняют миграцию последовательно.
Живой прогон миграций, откат и восстановление ещё требуют проверки.

Экспортируйте проверенные веса версии MLflow в неизменяемый OCI-артефакт,
задайте теги `cozyai.oci=registry/repo@sha256:...` и
`cozyai.format=safetensors|gguf|onnx`, затем:

```sh
# MLFLOW_TRACKING_TOKEN получается клиентом OIDC организации.
go run ./cmd/workbench-model --mlflow https://mlflow.bank.example \
  --registered-model credit --model-version 3 \
  --namespace tenant-bank-nonprod --name credit-v3 > credit-v3.json
```

Вывод — GitOps-кандидат с обязательной подписью и выключенным remote code,
без разрешения обслуживать запросы. После применения через nonprod Git
контроллер приобретения независимо сканирует артефакт и вычисляет digest.
`registry.ApprovalPayload` строит запрос AEP только для Ready Model актуального
поколения. AEP повторно проверяет объект и требует другого человека. Текущий
обработчик AEP требует уже существующую Model, поэтому конкретная цепочка:
версия MLflow → отсканированный кандидат Model → model-approve → одобренная
Model → model-promote. Теги MLflow не дают полномочий на развёртывание. Обработчик
AEP — внешняя интеграция, он не поставляется этой веткой.

## Qdrant организации

Тот же чарт кластера приложений имеет opt-in `qdrant.enabled`: минимум три peer-а,
распределение по узлам, сохраняемые PVC зашифрованного класса и PDB на один узел.
Нужны проверенный образ по digest, `tlsSecret` с `tls.crt`, `tls.key`, `ca.crt`,
`apiKeySecret` с раздельными `api-key` и `read-only-api-key`. SAN сертификата
покрывают API Service и DNS peer-ов. Образ должен содержать пути бинарника Qdrant
и `/bin/sh`, использованные чартом; проверяется именно выбранный образ.

REST и межузловой транспорт работают по TLS; REST требует сертификат клиента.
NetworkPolicy допускает REST только от pod-ов того же namespace с меткой
`ai.aenix.io/qdrant-access: "true"`, peer-трафик — только между Qdrant pod-ами.
Сервис поиска использует read-only ключ, доверенные ingestion job-ы — ключ записи.
Телеметрия и неразрешённый egress выключены. TCP readiness подтверждает только
открытый сокет; на стенде нужно проверить `/readyz`, `/cluster` с mTLS и
восстановление кворума. Создание коллекций/индексов, выгрузка snapshots в бакет,
восстановление и ротация сертификатов peer-ов остаются условиями выпуска.
Временный каталог snapshots не является резервной копией.

## Поиск RAG

`cmd/workbench-api` работает в app cluster, TLS-порт 8443. Параметры выводятся
через `-h`: tenant, группа организации, HTTPS issuer/audience, HTTPS gateway
`/v1`, HTTPS Qdrant организации и коллекция, `QDRANT_API_KEY`, TLS-файлы.
Корпоративные CA задаются стандартными настройками Go. Входящие соединения требуют
сертификат от `--client-ca`; ingress подключается к backend по mTLS.
`--client-cert`/`--client-key` используются при обращении к gateway и Qdrant.
Проверка OIDC обязательна независимо от mTLS.

Файл `knowledge.json`, проецируемый из конфигурации Kubernetes, содержит:

```json
{"name":"policies","embeddingModel":"approved-embed","dimensions":1024,"groundingModel":"approved-judge","suspended":false}
```

Он перечитывается при каждом запросе. Автоматическая проекция AIKnowledgeBase
и reconciliation ресурсов ещё не реализованы: CRD не устанавливает готовую БЗ.

`POST /v1/search` принимает только `query` и `limit` 1–100 с OIDC bearer token.
Tenant/группы из тела не принимаются. Проверяются issuer, audience, expiry,
subject, группа организации и возраст токена. Эмбеддинги используют токен
пользователя и `X-Tenant`. Обязательный prefilter Qdrant содержит tenant, БЗ,
группы и свежесть прав источника. Payload: `tenant`, `knowledge_base`, `document`,
`groups`, `acl_checked_at` (Unix milliseconds), `text`; point ID — UUID.
Нужны keyword-индексы tenant/knowledge_base/groups и integer-индекс
acl_checked_at, правильная размерность вектора; автоматическая установка
индексов пока отсутствует.

Права истекают через 14 минут даже при отказе синхронизации, deadline запроса —
30 секунд. Будущие timestamps, пустые группы и неизвестные субъекты запрещены.
Для групп токена действует такой же предел свежести. Коннектор обязан проверять
актуальные права вместе с наследуемыми ограничениями; обновлять lease по кэшу
нельзя. Библиотека ingestion удаляет старые фрагменты перед записью новых,
делит UTF-8 по символам, ограничивает batch эмбеддингов, сохраняет ACL на каждом
фрагменте и отклоняет права, истёкшие во время обработки. Адаптеры S3,
SharePoint, Confluence, upload, изолированный Docling, расписание и защита от
конкурирующих ingestion ещё не готовы. Публичного upload API нет.

Grounding helper вызывает одобренного judge через gateway, проверяет порог и
известные ID источников, запрещает ответ при ошибке. Это не доказательство
истинности и пока не часть API генерации ответа. Аудит содержит только subject
и ID фрагментов; надёжная доставка в AEP ещё не подключена. Тексты/токены не
журналируются.

## Чат, трассы и лицензии

LibreChat и Langfuse **не развёртываются**. Ещё нужны шифрование всех путей
сохранения чата, повторная проверка ACL истории/трасс, content-log-access и
криптоуничтожение OpenBao. Универсальный hook guardrails этого не обеспечивает.

LibreChat требует MongoDB, лицензия которой не соответствует требованию OSI:
[конфигурация LibreChat](https://www.librechat.ai/docs/configuration/librechat_yaml/object_structure/config),
[FAQ MongoDB](https://www.mongodb.com/legal/licensing/server-side-public-license/faq).
Решение о границе поставки пока не принято. MongoDB и непроверенная замена не
включены. [Ядро Langfuse — MIT](https://langfuse.com/faq/all/self-hosting-langfuse),
платные governance-функции нельзя считать доступными в ядре. Qdrant, MLflow,
oauth2-proxy — Apache-2.0, JupyterHub — BSD-3-Clause. Полный аудит SBOM/лицензий
образов остаётся условием выпуска.

См. [E/J](../tests/scenarios/e-workbench.md) и
[S/K](../tests/scenarios/s-workbench.md). Unit-тесты и рендер чарта не заменяют
стендовые E5/E6/J4/J5. Пока остаются эти пробелы, `workbench.DONE` не создаётся.
