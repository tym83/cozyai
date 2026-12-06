# Профиль LibreChat для gateway и Keycloak

Это **компонент конфигурации и проверки контрактов**, а не развёрнутый чат.
Хранение LibreChat, шифрование/актуальные ACL истории, общее хранилище сессий и
полная связка login → gateway остаются условиями выпуска. Профиль не выключает
сохранение сообщений в БД; применять его к обычному LibreChat как готовую защиту
истории нельзя.

`images/workbench-librechat/profile.mjs` создаёт управляемую провайдером часть
конфигурации для commit `d4e85d2205c78413ee27d631d7e3b7313556f21d`. Renderer читает
до 32 KiB JSON со stdin и выводит bundle `revision`, native `config` и несекретный
`environment`:

```sh
node images/workbench-librechat/render.mjs < profile.json > generated-profile.json
```

Вход без credentials:

```json
{
  "tenant": "tenant-bank",
  "gatewayOrigin": "https://ai.example.com",
  "chatOrigin": "https://chat-bank.example.com",
  "sessionStoreOrigin": "rediss://valkey-bank.example.com:6379",
  "issuer": "https://id.example.com/realms/bank",
  "clientID": "bank-chat",
  "audience": "cozyai-gateway",
  "requiredRole": "chat-user",
  "models": ["approved-chat"]
}
```

Профиль фиксирует HTTPS gateway `/v1`, статический `X-Tenant`, список из 1–64
моделей без discovery и `Authorization: Bearer {{LIBRECHAT_OPENID_ACCESS_TOKEN}}`.
`apiKey` — строка `cozyai-no-shared-credential`, не действующий ключ и не JWT.
Отсутствующий пользовательский токен не должен заменяться привилегированным ключом
приложения. Произвольные поля, URL/ключ пользователя и свои headers не принимаются.
Дополнительные генерации заголовков и activity/phase/reasoning labels, browser
telemetry и поиск отключены. Это предотвращает дополнительные вызовы и поисковые
копии, но не реализует шифрование или запрет всех путей сохранения истории.

Настройки включают custom endpoint, Keycloak code flow с PKCE, проверку realm-роли
в access token, отдельную audience gateway, лимиты session/reuse 840000 мс и Secure
cookie. Password/passkey login, локальная регистрация, смена email и generic role
sync отключены; social registration разрешает Keycloak-пользователей после проверки
роли upstream. Секретов в результате нет: deployment отдельно получает управляемые
OpenBao/Secret credentials OIDC client/session, JWT, шифрования и подключения к
проверенным DocumentDB/session store. Конфигурация остаётся под управлением GitOps.

В Keycloak добавляйте audience gateway и группы организации в **access token**, не
ID token чата; lifetime access token — не больше 840 секунд. Realm-роль ограничивает
вход в чат, но tenant membership, подпись/issuer/audience/expiry, guardrails и учёт
по пользователю проверяет gateway. Mongo user ID или `X-User` не заменяют subject
bearer-токена. Одной настройки reuse недостаточно для SLO отзыва 15 минут: нужны
проверки refresh, общих сессий и gateway.

## Исполняемые проверки

В builder/CI с Node 24.12.0:

```sh
npm ci --prefix tests/e2e/librechat --ignore-scripts --no-audit --no-fund
node --test images/workbench-librechat/profile.test.mjs
node tests/e2e/librechat/fetch-upstream.mjs
node --test tests/e2e/librechat/identity.test.mjs
```

Загружаются закреплённые OIDC/expiry, конечные header/environment resolvers,
их provider/MCP helpers и MIT license;
SHA-256 проверяется до импорта, npm dependencies закреплены integrity-lock.
Исполняются исходные token helpers; заменён только приёмник логов. Проверяются
два пользователя, ротация токена, запас freshness 30 секунд, различение access/ID,
пустой контекст и отсутствие токенов в логах. Изменённые, слишком большие и
неприватные файлы источника отклоняются. Исходный `resolveConfigHeaders` проверяется
с чередованием пользователей, свежими конфигурациями после ротации токенов,
просроченными/отсутствующими credentials и canary повторного раскрытия переменных
окружения. Отсутствующие OpenID credentials вызывают 401; для контекста без OpenID
credential header удаляется. Постоянный заголовок организации не подменяется
tenant вызывающего кода. Повторное разрешение внутри запроса идемпотентно.
Тестовый provider barrel экспортирует исходные helpers; из проверенного по хэшу
parser-модуля выделяется только полная функция `isEphemeralAgentId`, не имеющая
зависимостей, чтобы не загружать посторонние UI/schema packages. Логика resolver
не заменяется.

Разрешённые конфигурации содержат credentials; их нельзя кэшировать или разделять
между пользователями и запросами: upstream считает уже обработанную карту
окончательной. Тесты создают отдельную глубокую копию на запрос и обновление токена;
жизненный цикл конфигурации полного приложения и SDK transport ещё не квалифицированы.
Helpers декодируют уже доверенный контекст и не заменяют проверку JWT-подписи,
callback или полный refresh coordinator. Отсутствующие expiry metadata не становятся
доверенными. Удаление заголовка также не доказывает поведение SDK fallback:
интеграционный тест должен подтвердить отказ настоящего gateway для API-key sentinel.

`tests/e2e/workbench_chat_sso.py` проверяет начальный redirect отдельного живого
стенда: два независимых HTTPS GET `/oauth/openid` за 60 секунд, явный CA, без
ambient proxy и без перехода по redirect. Требуются 302 на endpoint заданного
realm, `response_type=code`, S256 с каноническим challenge длиной 43 символа,
точные client/callback/scopes, ограниченный state и один Secure/HttpOnly/host-only
`connect.sid` со сроком до 900 секунд относительно Date ответа. State, challenge
и cookie должны различаться. В результате нет токенов, cookie или URL.

Приватный JSON config (0600):

```json
{
  "fixture": "workbench-e2e-chat",
  "chat_origin": "https://chat-fixture.example.com",
  "issuer": "https://id.example.com/realms/bank",
  "client_id": "bank-chat",
  "ca_file": "/private/organization-ca.pem"
}
```

Запуск на стенде/builder: `python3 tests/e2e/workbench_chat_sso.py --config /private/chat-sso.json`.
Создаются только неаутентифицированные authorization-сессии, пароли не передаются,
IdP redirects не выполняются, число завершённых логинов — 0. Живая проверка остаётся
NOT RUN без AppCluster fixture. Успешный redirect не подтверждает callback,
logout/revocation, provisioning пользователей, фактический gateway metering или
контроль доступа к сохранённому содержимому.

Закреплённые исходные контракты и ссылки приведены в [EN-версии](workbench-librechat-identity.md).

Профиль требует один TLS origin Valkey без credentials, пути БД и query overrides.
`USE_REDIS=true` исключает выбор памяти отдельного процесса фабрикой сессий;
`REDIS_KEY_PREFIX` закреплён за организацией. Отдельные ACL username/password
Valkey передаются через Secret с ограничением ключей этим префиксом. Сам префикс
не является границей авторизации. CA организации монтируется в
`/etc/cozyai/session-ca/ca.crt`; до запуска необходимо проверить наличие и чтение
файла: upstream при ошибке чтения использует системный trust store. Cluster mode,
очередь команд при отключении и хранение потоков содержимого в Redis выключены.
Тайм-аут соединения — 3 секунды, число попыток — 3. Это не шифрование значений
сессий и не подтверждение refresh/failover между репликами.
