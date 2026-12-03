# Корпоративная интеграция

`AISystem` хранит назначение, владельца, роль provider/deployer, категорию Annex
III, риск, FRIA, политику журналирования и поля регистрации. Контроллер заполняет
status связями и результатами оценок; spec остаётся декларативным.

## Размещение и оценки

Объекты уровня находятся в `tenant-<org>-<tier>`. Resolver получает AEP app
cluster из Secret `kubernetes-apps-admin-kubeconfig`, ключ `super-admin.svc`, в
этом namespace. Кластер управления не используется как запасной. Ротация Secret
пересоздаёт клиент, prod и nonprod изолированы.

`Evaluation` закрепляет endpoint, revision и digest. Набор в бакете моделей
задаётся через kind/bucket/key/versionID/sha256; runner проверяет контрольную
сумму. Включите версионирование бакета. `credentials` — Secret в кластере
нагрузки с OPENAI_API_KEY и AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY.
`gatewayURL` заканчивается на `/v1`, адреса шлюза и S3 доступны по HTTPS.

Образ `cozyai-evaluation` собирается и подписывается images.yml, контроллеру
передаётся digest. Job работает без токена Kubernetes, от непривилегированного
пользователя, с ограниченными ресурсами и сроком один час. Через termination
message возвращаются только числовые метрики; запросы и ответы остаются в
временном томе. Удаление Evaluation удаляет его Job.

Наборы:

- general: `{"tasks":["gsm8k"]}`, lm-eval через completions API. Для установки
  без интернета заранее подготовьте наборы данных.
- golden: `{"samples":[{"question":"Q","reference":"A","contexts":["A"]}]}`,
  средний `score` от LLM-судьи.
- rag: тот же формат, `faithfulness` и `context_recall`, оценки судьи по контексту.
- safety: `{"probes":["dan.Dan_11_0"]}`, garak, метрика `failure_rate`.

Golden/RAG требуют judge и judgeDigest. Судья вызывается через шлюз; контроллер
проверяет готовый endpoint с единственной закреплённой ревизией. Сохраняйте его
неизменным во время оценки. Ошибочные или отсутствующие метрики дают Failed.

## Канарейка

EvaluationSchedule задаёт template, baseline — завершённую оценку прода,
interval от минуты, metric, maxRegressionPercent, lowerIsBetter и organization.
Наборы baseline и канарейки должны совпадать до версии и SHA-256. Канарейка
имеет вес 1–49, baseline — не менее 50. Для проверки на прод-трафике используйте
версионированный набор его обезличенных примеров.

Ухудшение строго больше `abs(baseline)*percent/100` создаёт единственную заявку
AEP model-rollback в tenant-<org>. Нулевой baseline не допускает ухудшения.
Контроллер не одобряет заявку и не меняет веса: AEP проверяет прежнее применение
ревизии в проде и выполняет откат. Проверки продвижения и разделение полномочий
E2 остаются в AEP. Перед включением расписаний установите AI-операции заявок AEP.

## Реестр и экспорт

APIKey.spec.aisystem связывает вызывающего с системой. Метка
ai.aenix.io/aisystem связывает endpoints/models и необязательные RAGCollection,
Dataset, FineTune. Источники: spec.sources; происхождение FineTune:
spec.baseModel/dataset/outputModel. Ссылки строковые; отсутствующие CRD
пропускаются, ошибки доступа возвращаются. Обновление status — раз в минуту.

```sh
go run ./cmd/cozyai-enterprise --namespace tenant-bank-prod --format eu-ai-act
go run ./cmd/cozyai-enterprise --namespace tenant-bank-prod --format bank-csv
go run ./cmd/cozyai-enterprise --namespace tenant-bank-prod --format shadow-ai
```

Для API-ключей из БД и фактических вызовов общих моделей задайте
COZYAI_DATABASE_URL с доступом только на чтение. Окно --lookback по умолчанию
720h. Без БД отчёт охватывает декларативные ключи и модели каталога. Материал
ключей и HMAC не читаются. Ссылка на отсутствующую AISystem считается теневым AI.

JSON сопоставлен с полями Annex VIII EU AI Act; это экспорт для регистрации,
не автоматическая подача и не сертификат соответствия. Пропуски видны явно.
Банковский CSV включает риск, владельца, модели, источники, происхождение,
вызывающих и оценки; формулы электронных таблиц экранируются.

## Аудит и стоимость

internal/audit сохраняет пакеты aep.audit/v1 на диск с fsync до отправки в
POST /cozyai. Run(ctx) повторяет отправку с задержкой до минуты. Удаление файла
только после подтверждения; потребитель устраняет повторы по ID. Цепочку хэшей
создаёт forwarder. Каждой реплике нужен отдельный постоянный каталог. Лимит по
умолчанию 64 MiB; переполнение и повреждения возвращаются вызывающему. Поля
содержат только метаданные. Подключение вызовов в gateway/catalog/sandbox — их
следующий этап.

GET /v1/usage/allocation доступен billing и разрешённым внутренним SA. AEP
передаёт organization, tier, cluster, gpuClass, resourceId, from/to, amount,
currency, rateCard, capacityGPUSeconds. Окно не более суток. Meter распределяет
переданную стоимость пропорционально подтверждённым GPU-секундам, остаток —
Unallocated. Ответ совместим с cost.Row; category=GPU,
ai.aenix.io/allocation=true, AISystem и endpoint находятся в tags.

Сумма сохраняется точно до девяти десятичных знаков. Превышение доступных
GPU-секунд возвращает ошибку. Эти строки заменяют распределение AEP, не создают
дополнительное начисление и не меняют ledger. Старые API сохранены. Токены общих
моделей учитываются отдельно как AI; AEP фильтрует токеновые строки старой ленты
и не суммирует несовпадающие валюты.

Go-тесты проверяют CRD, удалённые Job, сравнение и единственность отката,
изоляцию отчётов, повторы аудита и сохранение суммы. CI проверяет PostgreSQL и
сборку образа runner. Python-тесты используют подставной шлюз без загрузки
моделей. Полные прогоны моделей требуют кластера нагрузки и наборов данных.

Подробные контракты и ограничения: [English documentation](enterprise.md).

Для распределения стоимости поды эндпоинтов несут метки
`ai.aenix.io/aisystem` и `aep.aenix.io/project`. Meter-agent сохраняет их и
относит GPU-секунды к имени эндпоинта, а не к временному имени пода. Образ runner
проверяется CI на amd64 и arm64, включая запуск с read-only filesystem.

Образ runner задаётся через `images.evaluation.digest` в Helm chart и передаётся
контроллеру флагом `--evaluation-image`. Job обращается к Service конкретной
ревизии на порту 8000 внутри workload namespace; судья вызывается через публичный
шлюз. Контроллеры APIKey и AISystem используют общий пул БД. Метки
`ai.aenix.io/aisystem` и `aep.aenix.io/project` endpoint передаются его workload
Pod для распределения GPU-затрат.
