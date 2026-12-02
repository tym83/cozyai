# Стенд cozyai

Стенд работает на общем кластере воркшопов (`admin@workshop`, Cozystack 1.7.1, Talos) и воплощает раздел 12.1 дизайна: один арендатор провайдера, два арендатора-клиента со своими ComputePlane, имитация GPU внутри этих ComputePlane и база платформы. Всё, что есть на стенде, описано манифестами в `stand/manifests` и применяется скриптом `stand/up.sh`, поэтому стенд можно пересобрать по одному этому каталогу.

## Что развёрнуто

| Объект | Где | Назначение |
|---|---|---|
| Арендатор `aiprov` | `tenant-root` → пространство имён `tenant-aiprov` | арендатор провайдера: данные платформы, публичные эндпоинты моделей |
| Арендаторы `aicust1`, `aicust2` | `tenant-root` → `tenant-aicust1`, `tenant-aicust2` | клиенты GPU-облака, `computeplane: true` |
| ComputePlane `computeplane` | пространство имён каждого клиента | управляющий слой Kamaji и пул `gpu` из двух рабочих машин KubeVirt (8 vCPU, 6Gi, роль `ingress-nginx`) |
| fake-gpu-operator 0.2.1 | внутри каждого ComputePlane, пространство имён `gpu-operator` | по 4 `nvidia.com/gpu` на узел, модель `NVIDIA-H100-80GB-HBM3`, 81559 MiB, имитация `nvidia-smi` и метрик DCGM |
| Postgres `cozyai` | `tenant-aiprov` | база платформы: два экземпляра, одна синхронная реплика по кворуму, хранилище `replicated`, 10Gi |
| Valkey `cozyai` | `tenant-aiprov` | хранилище лимитов: две реплики под наблюдением Sentinel, хранилище `replicated` |
| Ingress `computeplane-wildcard` | пространство имён каждого клиента | `http://*.<арендатор>.workshop.aenix.io` ведёт на собственный ingress-nginx ComputePlane |

Квоты ограничивают стенд сверху, чтобы он не теснил остальных арендаторов кластера: у `aiprov` 32 CPU, 48Gi памяти и 200Gi дисков, у каждого клиента 48 CPU, 40Gi и 200Gi. Cozystack превращает квоту `cpu` в `requests.cpu = cpu / 10` (коэффициент распределения CPU в KubeVirt), поэтому клиенту нужно 48, чтобы поместились поды управляющего слоя и две рабочие машины по 8 vCPU. В квоту дисков попадают и временные тома, которые создаются при импорте образа рабочей машины, поэтому во время пересоздания узлов объём дисков почти удваивается.

Рабочим машинам выделено по 6Gi памяти, потому что запросы памяти на кластере воркшопов почти исчерпаны (91–98 % на ws1–ws4). При 12Gi вторая машина каждого ComputePlane не находила себе узла.

## Как поднять стенд

```bash
stand/up.sh            # применить всё и дождаться готовности
stand/up.sh --check    # то же самое, затем проверить GPU и публичный HTTP
```

Скрипт можно запускать повторно без последствий. Он ожидает `~/workshop.txt` с контекстом `admin@workshop`; переопределить их можно переменными `MGMT_KUBECONFIG` и `MGMT_CONTEXT`. Если ComputePlane не становится готовым из-за того, что задание с bootstrap-токеном исчерпало попытки при медленном старте API, скрипт принудительно запускает сверку HelmRelease и ждёт снова.

## Доступ

Данные платформы доступны из управляющего кластера:

| Что | Сервис | Секрет |
|---|---|---|
| Postgres, запись | `postgres-cozyai-rw.tenant-aiprov.svc:5432` | `postgres-cozyai-credentials` (ключ `cozyai` — пароль пользователя `cozyai`), сертификат УЦ в `postgres-cozyai-ca` |
| Postgres, чтение | `postgres-cozyai-ro.tenant-aiprov.svc:5432` | тот же |
| Valkey, ведущий | `rfrm-valkey-cozyai.tenant-aiprov.svc:6379` | `valkey-cozyai-auth` (ключ `password`) |
| Valkey, Sentinel | `rfs-valkey-cozyai.tenant-aiprov.svc:26379` | тот же |

База данных называется `cozyai`, её владелец — пользователь `cozyai`.

Административный kubeconfig ComputePlane хранится в секрете `computeplane-cluster-admin-kubeconfig` (ключ `super-admin.svc`) в пространстве имён клиента. Он указывает на внутренний адрес `computeplane-cluster.tenant-<клиент>.svc:6443`, недоступный с ноутбука, поэтому `stand/cp-kubectl.sh` пробрасывает порт сервиса API Kamaji и сохраняет исправленный kubeconfig в `stand/.state/`:

```bash
stand/cp-kubectl.sh aicust1 get nodes -o custom-columns='NODE:.metadata.name,GPU:.status.allocatable.nvidia\.com/gpu'
```

## Как ставится имитация GPU

На управляющий кластер оператор не ставится. Его устанавливает в ComputePlane HelmRelease Flux, который лежит в пространстве имён клиента и подключается к ComputePlane через `spec.kubeConfig`; так же контроллер платформы будет ставить свой служебный набор в кластеры нагрузки. Здесь важны две детали.

HelmRelease помечен `sharding.fluxcd.io/key: tenants`. Основной контроллер Flux работает в сети узла и не разрешает имя `*.svc` из kubeconfig, а контроллер шарда арендаторов разрешает; оператор шардов заменяет эту метку на конкретный шард.

Модуль ComputePlane не передаёт узлам собственные метки, поэтому пул имитации выбирается по метке `kubernetes.io/os=linux`, и на стенде каждый узел ComputePlane считается GPU-узлом.

Значения оператора лежат в `manifests/04-fake-gpu-operator.yaml`.

## Публичные адреса

Имена `*.workshop.aenix.io` на любой глубине разрешаются в адрес корневого ingress `95.217.172.133` с классом `tenant-root`. Приложения управляющего кластера публикуются там через Ingress с `ingressClassName: tenant-root` и отдельным сертификатом Let's Encrypt на каждое имя (`cert-manager.io/cluster-issuer: letsencrypt-prod`), например `console.cp.aepdev.workshop.aenix.io`.

Получить собственный публичный адрес ComputePlane на этом кластере не может. Сервисы LoadBalancer вложенных кластеров обслуживает robotlb, который сейчас упирается в ограничение частоты запросов к API Hetzner Cloud, поэтому все такие сервисы на кластере висят в `pending`. Стенд ведёт трафик через корневой ingress: Ingress с маской отправляет `*.<арендатор>.workshop.aenix.io` на зеркальный сервис KubeVirt `computeplane-cluster-ingress-nginx`, а ingress-nginx внутри ComputePlane (класс `nginx`) разводит запросы по именам. Порт пода публикуется как `http://<под>-<порт>.<арендатор>.workshop.aenix.io` через Ingress внутри ComputePlane; именно так устроена проверка `checks/ingress-smoke.yaml`.

HTTPS на этих именах пока не настроен. Единственный решатель ACME работает по HTTP-01 и не может выпустить сертификат на маску, а сквозная передача TLS (SSL passthrough) на корневом ingress не сработала для имени с маской: запрос закончился ошибкой 504 с сертификатом по умолчанию. Остаются два пути: решатель DNS-01 для `workshop.aenix.io` и по одному сертификату на маску для каждого клиента на корневом ingress либо отдельный сертификат HTTP-01 на каждое опубликованное имя, который упрётся в ограничение Let's Encrypt в 50 сертификатов в неделю на `aenix.io`.

## Файлы

| Файл | Содержимое |
|---|---|
| `manifests/01-tenants.yaml` | три арендатора с квотами |
| `manifests/02-computeplane-*.yaml` | форма ComputePlane каждого клиента |
| `manifests/03-aiprov-data.yaml` | Postgres и Valkey `cozyai` |
| `manifests/04-fake-gpu-operator.yaml` | OCIRepository, значения и HelmRelease для каждого клиента |
| `manifests/05-ingress-computeplanes.yaml` | вход по HTTP с маской для каждого клиента |
| `checks/gpu-smoke.yaml` | под с одним GPU, который запускает `nvidia-smi` |
| `checks/ingress-smoke.yaml` | эхо-сервер по адресу `ingress-smoke-8888.<арендатор>.workshop.aenix.io` |
| `up.sh` | применяет манифесты по порядку и ждёт готовности; `--check` запускает проверки |
| `cp-kubectl.sh` | kubectl к ComputePlane через проброс порта |
