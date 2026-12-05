# Усиление защиты платформы

Профиль охватывает Go-компоненты платформы и объекты Kubernetes. Это не
сертификация всей платформы, ОС, Python, GPU или пользовательских образов.

Требуется Go не ниже 1.26.5: исходные TLS defaults 1.26.0 несовместимы
со строгими прогонами. Зависимости загружаются до включения test-only режима.

Сборки с суффиксом `-fips` используют `GOFIPS140=v1.0.0` (CMVP 5247).
При старте проверяются версия и активность модуля, а также контрольный вектор
HMAC-SHA256. Сам модуль Go выполняет собственные проверки целостности и
алгоритмов. Отключение FIPS через `GODEBUG` приводит к отказу старта.
Соблюдение условий сертификата и допустимой среды исполнения проверяет банк.
Python/OpenSSL в downloader не входят в границу Go-модуля: суффикс образа
не означает сертификации Python-криптографии.

TLS требует версии не ниже 1.2, для TLS 1.2 разрешены ECDHE RSA/ECDSA и AES-GCM,
группы P-256/P-384. В FIPS-сборках модуль ограничивает также TLS 1.3.
Политику внешнего ingress-контроллера и шифрование внутренних HTTP-соединений
настраивают отдельно. CI запускает ключевые пути с `fips140=only`; это режим
проверки, а не рекомендуемая настройка production. Хеши Lua-скриптов получает
Valkey; резервные идентификаторы batch используют SHA-256 UUIDv8.

В обоих чартах доступны `hardening.caBundleConfigMap`, `httpProxy`,
`httpsProxy`, `noProxy`, `privateOnly`, `internalIngressClass`,
`privateEgressCIDRs`. ConfigMap должен содержать полный одобренный PEM bundle
в ключе `ca-bundle.crt`. Пароли прокси нельзя хранить в values. Контроллер
переносит bundle в workload namespace и внедряет настройки во все контейнеры,
включая init-контейнеры, через `core.Apply`. Пользовательские значения
зарезервированных переменных заменяются. Приложения, игнорирующие переменные
CA/proxy, требуют отдельной интеграции; JVM требует trust store. После смены
корней перезапускайте процессы с кешированным TLS-пулом.

Private-only использует явно заданный внутренний IngressClass, запрещает
LoadBalancer/NodePort/externalIPs и публичные CIDR в управляемых сетевых
политиках. Egress разрешён к DNS и указанным частным подсетям. Укажите адреса
API Kubernetes, хранилища, прокси и внутренних маршрутов workload-кластеров.
Поскольку NetworkPolicy складываются, сторонние политики не должны разрешать
публичный egress. Сам ingress-контроллер, его адреса, DNS и сертификаты должны
быть внутренними. Имя класса само по себе этого не гарантирует.

Внутренние callback webhook разрешаются точным операторским списком
`serverless.webhookAllowedHosts`; loopback/link-local/metadata остаются запрещены.
При настроенном proxy прямого fallback нет.

Произвольный API hostname задаётся через `gateway.ingress.host`; адреса
serverless, meter и workload ingress настраиваются независимо. Межкластерные
вызовы сохраняют HTTPS и токены. Образы платформы distroless/non-root; чарты
задают read-only rootfs, RuntimeDefault seccomp, запрет повышения привилегий
и drop ALL. Записываемые данные помещаются в отдельные тома.

`go run ./tests/e2e/hardening` читает YAML/JSON из stdin и выдаёт JSON-аудит.
Для private-only добавьте `--private-only --internal-ingress-class=bank-internal
--corporate-ca --proxy`. Пустой набор Pod-шаблонов считается ошибкой.
Это CIS-подобная проверка объектов namespace; проверки узлов, kubelet, etcd
и API-сервера выполняются отдельным kube-bench. Примеры команд и values:
[English reference](hardening.md).

## SSH и browser terminal

Pod-access использует ECDH P-256/P-384, AES-128/256-CTR с HMAC-SHA256
(включая encrypt-then-MAC), подписи ECDSA P-256/P-384 и RSA-SHA2.
RSA-ключи — минимум 2048 бит. Неподдерживаемый host key останавливает запуск,
а неподдерживаемый authorized key отклоняется при reconcile GPUPod.
SSH GCM с внешним IV исключён из строгого профиля. TCP gateway использует
общую TLS-политику.

FIPS-образ явно отклоняет browser WebSocket terminal с HTTP 503: RFC 6455
требует SHA-1 handshake, запрещённый строгим профилем. В этом режиме доступны
SSH и TLS TCP. Обычные образы сохраняют browser terminal. Тесты проверяют
обычный сценарий и отказ в FIPS, без пропуска проверки.

CLI cozyai и pod-access также имеют standard/FIPS distroless образы.
Bootstrap проецирует CA перед установкой удалённого meter-agent и передаёт
корпоративные/private настройки в его chart. Flux post-render patches добавляют
CA/proxy в закреплённые controllers Kueue, agent-sandbox и Spegel, включая
configuration init container Spegel. Так же защищаются старые meter-agent charts,
которые игнорируют новые values. Патчи сохраняют args, credentials и mounts,
добавляют метку для private egress policy. Заменяемые charts должны сохранять
контракты workload/container и проходить render-аудит. Сторонние бинарники
не входят в инвентарь FIPS. Flux не обрабатывает Helm post-delete hooks Spegel:
они только очищают конфигурацию узла. Trust/proxy container runtime и registry
на узлах настраивает банк; доступ Spegel к containerd socket — отдельная
привилегированная граница узла.

## Identity-компоненты

Keycloak config CronJob запускается non-root с read-only rootfs и ограниченным
`/tmp`. Temurin entrypoint импортирует все PEM-сертификаты bundle во временный
JVM truststore (`USE_SYSTEM_CA_CERTS`); proxy передаётся через `KEYCLOAK_HTTPPROXY`.
Для произвольных JVM-workload по-прежнему нужен собственный адаптер.
Identity mTLS listeners используют общую TLS-политику и отдельный client CA.

OpenBao HelmRelease задаёт явные securityContext, ограниченный writable `/tmp`,
корпоративные CA/proxy и разрешённые TLS 1.2 suites. Это сторонний образ вне
границы Go FIPS сборки. Для банковского образа/зеркала задайте
`openbao.imageRepository` и `global.imageRegistry`. В private-only обязательно
укажите банковский `openbao.chartRepositoryURL`: публичное значение отклоняется.
K9 рендерит вложенный OpenBao chart и проверяет реальные Pod templates.
Для отключённого от интернета теста задайте `OPENBAO_CHART` (локальный chart 0.30.8)
или `OPENBAO_CHART_REPOSITORY` (банковское зеркало).

Политика TLS приложения также отклоняет согласованные TLS 1.3 suites вне AES-GCM в standard-сборках до передачи данных приложения, включая возобновлённые сессии. Проверки идентичности в существующих callbacks сохраняются. FIPS-сборки дополнительно ограничивают исполнение алгоритмов внутри валидированного модуля Go.

Downloader использует distroless Debian 13 и CPython 3.12 из builder на том же
Debian 13: ModelScan пока требует Python <3.13. Системный Python базы сохраняется,
но entrypoint явно запускает 3.12. На обеих архитектурах проверяются импорты
native extensions и реальный signing CLI. ORAS 1.4.0 и Python signing stack
включены в SBOM/scan; это сторонние компоненты вне инвентаря startup-проверок
собственных Go-команд платформы.

## Enterprise и evaluation

Инвентарь включает десять собственных Go-команд (20 standard/FIPS образов)
и два Python-образа evaluation/red-team. Для Python действуют distroless/non-root,
read-only rootfs, corporate CA/proxy, SBOM/VEX и provenance, но alias `-fips`
не создаётся: флаг Go не валидирует Python/ML-движки. Enterprise CLI выполняет
проверку Go policy до создания Kubernetes/DB клиентов.

Evaluation, garak и PyRIT Jobs используют `core.Apply`, включая проекцию CA
ConfigMap и private egress policy. Этот путь проверяется unit/render-тестами и
envtest с реальным API server. Квоты agents используют SHA скрипта, вычисленный
Redis; проверка распределённой конкуренции выполняется на реальном Valkey в
strict FIPS. Python-зависимости закреплены на исправленных совместимых версиях;
amd64/arm64 CI запускает реальные движки без GPU и скачивания моделей. Native
библиотеки переносятся в distroless вместе с точными Debian package metadata.

Training добавляет два standard Python-образа: всего 24 release subjects.
Стендовый probe использует distroless CPython. CUDA runtime сохраняет закреплённую
по digest базу LLaMA-Factory и поддерживает только amd64; это не distroless
и не Go FIPS. Для него обязательны SBOM, консервативный VEX, изолированный
provenance и запрет unresolved CRITICAL. Перенос GPU runtime на проверенную
distroless CUDA-базу пока не завершён. TrainingRuntime проходит через core.Apply
с CA/proxy и проверкой private egress. TrainJob создаётся отдельно ради владения
suspend со стороны Kueue и не содержит PodSpec. Корень контейнера read-only,
/tmp ограничен 1 GiB; сохраняются workspace и shared-memory volumes. Тест
отклоняет публичный CIDR хранилища checkpoint.
