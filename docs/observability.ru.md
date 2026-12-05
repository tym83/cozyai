# OpenTelemetry для банковского мониторинга

Все Go-процессы и Python runner оценки экспортируют метрики, журналы и трассы
по OTLP/HTTP. По умолчанию экспорт выключен. Он включается явной переменной
`OTEL_EXPORTER_OTLP_ENDPOINT`; `OTEL_SDK_DISABLED=true` отключает его.
Полные примеры и ссылки на документацию поставщиков: [EN](observability.md).

Go-процессы передают heap/goroutine-метрики каждые 15 секунд, стартовые события и
трассы. HTTP шлюза, serverless и meter передаёт длительность и статус ответа,
сохраняет streaming и W3C trace context. Контроллеры APIKey/AISystem/оценок и
доставка meter-agent создают операционные span. Python оценка передаёт длительность,
события начала/окончания и span без текста исключений, содержащего данные модели.
Рабочий sandbox API использует тот же SDK и HTTP-обёртку: streaming exec
сохраняется, команды, содержимое файлов и sandbox-токены не экспортируются.

В HTTP-телеметрию не попадают URL, параметры, заголовки, ключи, prompts и ответы.
Метрики Prometheus остаются доступны и подключаются через отдельный receiver.
Диагностическая телеметрия имеет ограниченные очереди и не заменяет устойчивый
регуляторный аудит. Завершение процесса ограничивает сброс очередей десятью секундами.

В каждом пространстве создайте через менеджер секретов `cozyai-telemetry` с
`OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_HEADERS` и ресурсными атрибутами.
Включите `telemetry.enabled` в чартах платформы и meter-agent. Контроллер получает
тот же Secret environment. В workload Secret оценки можно добавить OTEL-переменные.
Для корпоративного CA задайте `OTEL_EXPORTER_OTLP_CERTIFICATE` и смонтируйте сертификат.
Из кластера нагрузки используйте доступный HTTPS ingress с аутентификацией,
а не pod/service-адрес управляющего кластера. Токены в Git не сохраняются.

База `config/observability/collector.yaml` рассчитана на Collector Contrib 0.166.0:
TLS, ограничение памяти, batching, дисковая очередь. Нужны сертификаты в
`/etc/otel/tls` и постоянный том `/var/lib/otel`, Secret токена `/etc/otel/token/token`.
Receiver проверяет bearer-токен и TLS. Вход должен находиться за
аутентифицированным ingress с изоляцией арендаторов, лимитами и NetworkPolicy.
Загрузите базу и один overlay повторными аргументами `--config`:
`splunk.yaml`, `datadog.yaml` или `dynatrace.yaml`. Базовые BANK_OTLP_* задаются
и при overlay, поскольку Collector валидирует неиспользуемый exporter тоже.

Splunk использует SPLUNK_REALM/ACCESS_TOKEN и HEC_ENDPOINT/HEC_TOKEN/INDEX;
Datadog — DD_SITE/DD_API_KEY; Dynatrace — DT_ENDPOINT/DT_API_TOKEN, endpoint
заканчивается `/api/v2/otlp`. Выбирайте регион банка и минимальные ingestion-права.
CI проверяет конфигурации реальным бинарником Collector без отправки поставщикам.
Проверка фактической доставки требует токенов банка и результатов запроса K10.

`prometheus.yaml` собирает метрики аннотированных pod управляющего кластера;
задайте фактический порт и read-only discovery RBAC. В кластерах нагрузки
собирайте meter-agent локально. `alerts.yaml` содержит тревоги модельного риска;
подключите Alertmanager к системе инцидентов банка.

Аудит идёт через устойчивый клиент в AEP `/cozyai`; AEP обеспечивает цепочку хешей
и WORM. Его SIEM/syslog-выгрузка направляется в Splunk. Overlay `audit-syslog.yaml`
принимает RFC5424 TCP через TLS на 6514; ограничьте источник AEP и обеспечьте
взаимную аутентификацию. Receiver проверяет клиентский сертификат по
`/etc/otel/tls/ca.crt` и использует RFC6587 octet-counted framing, как AEP. Сохраняйте ID, последовательность и
хеши; выполняйте дедупликацию по ID. HEC — поисковая копия, а не замена
пятилетнему WORM-архиву. [Хранение и проверки MRM](mrm.ru.md).

CI также запускает настоящий Collector и проверяет приём OTLP с TLS/bearer и
аудита с mTLS/RFC6587 драйвером `tests/e2e/otel_collector.py`. Три сигнала и
событие аудита должны попасть в файловый экспортёр за 60 секунд; неверный токен
должен получить HTTP 401. Артефакт CI `mrm-collector-evidence` содержит полученные
записи, измеренное время и диагностику Collector. Синтетическая проба проверяет
транспорт, но не доставку в банковский кабинет поставщика или каждый компонент.

После интеграции controller задайте опубликованный дайджест runner в
`images.evaluation.digest`. `telemetry.enabled` настраивает также Deployment
контроллера. Для downloader, model-artifact и inference proxy создайте OTEL Secret
в каждом workload namespace, укажите имя в `controller.workloadTelemetrySecret`,
а фиксированные адреса Collector — в `controller.workloadTelemetryCIDRs`.
NetworkPolicy разрешает эти назначения только по TCP 443: используйте публичный
HTTPS ingress на этом порту. Движку модели telemetry credentials не передаются.
Downloader использует общий Python wrapper трёх сигналов, model-artifact и оба
режима proxy — Go SDK. Чарт закрепляет подписанные образы controller/downloader с этими
настройками. При переопределении образов публикуйте и закрепляйте совместимые
сборки: прежние образы не содержат добавленных флагов и SDK.

Сервис GPUPod `pod-access` использует тот же opt-in Secret платформы и экспортирует
HTTP spans без WebSocket-токенов, URL и содержимого терминала. Аудит сессий
остаётся отдельным существующим JSON-потоком. Драйвер приёмки по умолчанию
проверяет все процессы, включая workload helpers; `--services` явно задаёт
состав установки с отключёнными компонентами и сохраняется в доказательствах.

Интеграция bootstrap сохраняет его controller setup и GitOps admission server.
GitOps webhook использует HTTP-телеметрию только с метаданными; CLI `cozyai export`
передаёт стандартные lifecycle-сигналы как `cozyai-cli` и завершает экспорт перед
выходом. Манифесты и тела admission-запросов не добавляются в атрибуты телеметрии.

Чарты закрепляют подписанные multi-arch образы controller/proxy, downloader/model-artifact,
evaluation, gateway, serverless, meter, meter-agent, sandbox-api и pod-access
с поддержкой телеметрии. Gateway и serverless сохраняют отдельные mTLS listeners
и проверку SPIFFE; HTTP instrumentation применяется и к ним. Проверка TLS handshake
через обёртку покрывает действительный, отсутствующий и просроченный клиентский
сертификат. Содержимое сертификатов не добавляется в телеметрию.

Red-team runner использует общий Python OTLP wrapper как `cozyai-redteam`.
Три сигнала содержат только lifecycle metadata; вывод движков, prompts и
исключения не включаются.

Guardrails экспортирует сигналы `cozyai-guardrails` и `cozyai-guardrails-worker`.
Оба контейнера получают локальный Secret OTLP только при явном включении
телеметрии. Добавьте адрес Collector банка в `guardrails.egress`: политика
запрета исходящего трафика сохраняется. CPU worker записывает фиксированные
имена операций запуска и запросов, длительности и факт завершения, без
содержимого запросов и текста исключений. K10 учитывает оба процесса при
установленном guardrails.
