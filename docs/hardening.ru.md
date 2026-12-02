# Усиление защиты платформы

Профиль охватывает Go-компоненты платформы и объекты Kubernetes. Это не
сертификация всей платформы, ОС, Python, GPU или пользовательских образов.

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
