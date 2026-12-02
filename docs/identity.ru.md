# Корпоративная идентичность и ключи банка

Профиль `identity.enabled` включает общий OIDC/mTLS-контур gateway и serverless.
Подробные примеры YAML и контракт PAM приведены в [английской инструкции](identity.md).
Keycloak 26.8.1 предоставляет поддерживаемый SCIM 2.0 под Apache-2.0; конфигурацию
realm применяет keycloak-config-cli 6.6.0. Сам Keycloak, его отказоустойчивая БД,
HTTPS и резервное копирование — инфраструктура банка.

## Вход и права

Для каждого issuer задаются точный audience, явные соответствия групп tenant/role
и политика MFA. `requiredAMR` требует все перечисленные методы, `requiredACR` —
один из разрешённых уровней. Если указаны оба поля, проверяются оба. Значения
должны соответствовать реальной политике Entra ID, Okta или Ping: произвольное
`acr=1` само по себе не доказывает MFA. OIDC и SAML также поддерживаются через
настраиваемые провайдеры Keycloak; проверка подписи обязательна.

Роли: `admin`, `developer`, `billing`, `viewer`; сохранены `super-admin`, `use`,
`view` Cozystack. Только разработчики и администраторы могут выполнять inference
и отправлять задания. `X-Tenant` выбирает имеющееся членство, но не создаёт его.
Issuer входит в идентификатор учёта, поэтому одинаковый `sub` разных IdP не
объединяет их лимиты. Альтернативная аутентификация использует существующие
проверки, ограничения и учёт соответствующего сервиса; отдельного пользовательского
бюджета токенов у serverless нет — сохраняются его ограничения очереди и GPU-учёт.

Токен старше 300 секунд требует обновления. Можно уменьшить
`maxTokenAgeSeconds`. Подпись, issuer, audience, expiry и not-before проверяются.
Удалённая группа может сохранять доступ до окончания этого окна; при деактивации
нужно отзывать refresh/session у корпоративного IdP. Entra group-overage ссылки
не раскрываются автоматически: применяйте назначенные приложению группы или broker.

Для SPIFFE задаются точные URI → tenant/role и Secret `tlsSecret` с `tls.crt`,
`tls.key`, `ca.crt`. Клиентский сертификат проверяется непосредственно сервисом;
заголовки с сертификатом игнорируются. Требуется ровно один URI SAN. Для mTLS
используются отдельные L4 passthrough hostname и порт 8443. Существующий HTTPS ingress
на порту 8080 сохраняет маршруты клиентов с токенами, serverless workers и meter.
Без сертификатов можно использовать HTTPS-терминацию на доверенном ingress, но
аутентификация SPIFFE в таком режиме недоступна. После смены trust bundle или
сертификатов выполняется rolling restart.

## Keycloak, SCIM, MFA

В `identity.keycloak` задаются URL, realm, точные redirect URI, группы, провайдеры
и `identityProviderMappers`. OIDC использует authorization/token/JWKS URL и issuer
из метаданных банка. SAML использует SSO/SLO URL, entity ID и подписывающий
сертификат; assertion и authentication request подписываются. Групповые mapper
привязываются к точным корпоративным идентификаторам, без угадывания по имени.
Для каждой группы выбирается один источник членства — SCIM или broker mapper.

Secret конфигуратора содержит `KEYCLOAK_CLIENTID`, `KEYCLOAK_CLIENTSECRET`,
`SCIM_CLIENT_SECRET` и секреты провайдеров. Пароли не помещаются в Helm values.
Конфигуратор сохраняет provisioned пользователей и группы; CronJob запускается
каждые пять минут и применяет изменения credentials и политики. Realm и политика
декларируются объектами Kubernetes; каталог пользователей хранится в Keycloak,
а не в runtime-БД платформы.

SCIM доступен по `/realms/<realm>/scim/v2`, OAuth client credentials клиента
`cozyai-scim`, audience совпадает с полным URL SCIM. Клиент получает `manage-users`,
но не права настройки realm. Keycloak защищает административные ресурсы.
Браузерный и post-broker flow требуют OTP, включено обязательное enrollment;
password grant, саморегистрация и remember-me отключены. PKCE — S256. Нельзя
добавлять обходные grants/flow overrides к клиенту, публикующему MFA assertion.
MFA master realm и административного интерфейса PAM отдельно обеспечивает банк.

## OpenBao и HYOK

`openbao.enabled` создаёт Flux HelmRelease: OpenBao 2.6.6, три Raft-реплики,
TLS, постоянные data/audit volumes. Банк предоставляет внешний KMS, TLS Secret,
параметры seal через Secret env references и quorum инициализации. Root token
не создаётся и не сохраняется chart. После bootstrap его нужно отозвать.

Поддерживаются `kmip`, `awskms`, `azurekeyvault`, `gcpckms`, `transit`. KMIP
требует заранее созданного wrapping key и Encrypt/Decrypt. Для Thales CipherTrust
и Entrust необходим реальный прогон совместимости; программный тест transit не
является такой сертификацией. Обновление до 2.7 заблокировано до интеграции внешних
плагинов облачных seal. Точные параметры приведены в английской инструкции.

`BAO_ADDR`, краткоживущий `BAO_TOKEN` и `TENANT=tenant-bank` передаются
`scripts/identity/openbao-bootstrap.sh`. Скрипт включает audit и transit,
создаёт неэкспортируемый KEK арендатора и отдельную encryption policy. Привязка
policy к workload auth выполняется по правилам банка. Постоянный audit-файл
нужно доставлять в SIEM с контролем задержки и сохранности.

Внешний seal защищает root OpenBao; transit KEK оборачивает DEK данных. Отзыв
внешнего ключа не стирает ключи из памяти уже распечатанного процесса. Для
решения внешнего KMS на каждой операции нужен отдельный банковский transit endpoint;
одного seal недостаточно. Это существенная граница HYOK.

Криптоудаление: остановить доступ и запись, очистить кэши, включить
`deletion_allowed`, удалить все версии tenant KEK и проверить отказ decrypt.
Старые Raft snapshots могут восстановить удалённый ключ. Их нужно уничтожить
вместе с репликами либо уничтожить отдельный внешний wrapping key изолированного
экземпляра этого арендатора. Нельзя уничтожать общий seal для удаления одного
арендатора. До подтверждения уничтожения резервных ключей нельзя заявлять
необратимое удаление.

## Срочный доступ через PAM

`gateway.config.pam` включает `POST /admin/v1/breakglass`: точные SPIFFE ID
прокси, группы операторов, allowlist target → namespace/ServiceAccount, audience
Kubernetes, HTTPS hook и Secret-файл hook token. Chart даёт gateway только
TokenRequest для указанных ServiceAccount. Сами аккаунты и минимальные RoleBinding
банк создаёт в проверяемом Git; автоматического cluster-admin нет.

PAM-прокси передаёт MFA-токен человека, свой mTLS-сертификат, target, номер инцидента
и причину. Hook обязан подтвердить одобрение, включённую запись сессии и сохранение
аудита в SIEM. После mint выполняется второе подтверждение `breakglass.issued`.
При отказе любого этапа credential клиенту не возвращается. Время жизни — до
600 секунд с допуском часов API server пять секунд. Hook не получает credential.

Credential получает только прокси; он обязан запрещать экспорт, направлять весь
трафик через recorder и завершать сессию по expiry. Session ID связывает запись,
аудит и выдачу. Это контракт подключения PAM, а не встроенный recorder и не
сертифицированный коннектор CyberArk. Ложное подтверждение внешнего hook нарушает
доверительную границу.

## Проверки

Unit/render тесты проверяют MFA, tenant isolation, issuer collision, expiry,
поддельные сертификатные заголовки, отказ записи/аудита и конфигурацию chart.
CI `identity` запускает настоящий Keycloak и OpenBao с одноразовыми данными.
Драйверы стенда:

```sh
python3 tests/e2e/identity.py scim --url https://identity.bank.example/realms/cozyai/scim/v2 --token-file /secure/scim-token
python3 tests/e2e/identity.py shredding --url https://bao.bank.example:8200 --token-file /secure/test-token
```

SCIM-драйвер создаёт и удаляет только собственные тестовые объекты. K7 проверяет
ротацию, удаление и десять отказов расшифрования; он не доказывает уничтожение
snapshots или памяти. Пороговые значения и отдельные appliance/pilot проверки
описаны в [K6/K7](../tests/scenarios/k-bank.md).
