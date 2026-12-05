# Обучение, NVIDIA NIM и разделение GPU

`AITrainingJob` — namespaced-ресурс управляющего кластера. Пакет
`training.Setup(mgr, core.Options)` получает кластер нагрузки через resolver,
проверяет бюджет всей группы и создаёт там Kubeflow `TrainingRuntime` и `TrainJob`.
JobSet создаёт Trainer. Пользовательский код не запускается в `cozy-ai`.

## Установка и совместимость

Рендер проверяется по сохранённым схемам **Trainer 2.4.0**,
`trainer.kubeflow.org/v1alpha1`. Через GitOps установите Trainer, совместимый с ним
JobSet и **Kueue 0.20** в кластер нагрузки. Включите интеграцию
`trainer.kubeflow.org/trainjob` и TopologyAwareScheduling. LocalQueue `cozyai` должна
ссылаться на ClusterQueue с бюджетом GPU, CPU, памяти и RDMA. Не включайте для
одного задания одновременно workload-aware scheduling Trainer и Kueue.
Контроллеры зависимостей нельзя удалять до освобождения finalizer заданий.
Драйверы GPU и переразбиение устройств эта функция не устанавливает.

Workload-учётной записи контроллера нужны CRUD для `trainjobs`/`trainingruntimes`,
чтение ConfigMap/Secret/Pod и apply/delete NetworkPolicy/namespace. Арендатор
управляет `AITrainingJob`, но не производными заданиями и метками учёта.
Схемы и ссылки upstream находятся в `internal/controller/training/testdata`.

## Задание и входные данные

Полный YAML-пример и формат `train.yaml` приведены в [английской версии](training.md).
Основные поля `spec.task`: образ по digest, имя неизменяемой ConfigMap с ключом
`train.yaml`, метод `lora` или `full`, число узлов, класс и количество GPU на узел,
параметры S3 и интервал checkpoint в шагах. `task` неизменяем; для другого образа
или данных создайте новое задание. `nodeResources` задаёт CPU/RAM на узел
(по умолчанию 1 CPU/4Gi; RAM также ограничена limit), `scratchSize` — размер
локальной рабочей области и запрос ephemeral storage (по умолчанию 20Gi).
При проверке бюджета ресурсы умножаются на число узлов. Для smoke-стенда
задайте 1 CPU, 2Gi RAM и scratchSize 2Gi; для full fine-tuning учтите RAM
процессов и shared memory. Изменяемый переключатель — `spec.suspended`.

ConfigMap и Secret должны существовать в namespace нагрузки. Secret содержит
`AWS_ACCESS_KEY_ID` и `AWS_SECRET_ACCESS_KEY`; используйте External Secrets,
минимальные права на префиксы бакета, TLS, шифрование и политику хранения банка.
Секреты не копируются между кластерами и не попадают в status.

`Dockerfile.training` закрепляет LLaMA-Factory 0.9.4 для DDP/Linux amd64. Образ
собирается в CI, проверяет импорты runtime; перед использованием его следует
сканировать, подписать и скопировать в зеркало. `TRAINING_BASE` можно заменить
совместимым одобренным образом по digest. Веса моделей в образ не включены.

Раздел `cozyai_inputs` конфигурации задаёт `model` и `data`: `prefix`, ключ S3
`manifest` и SHA-256 самого манифеста. Формат:
`{"files":{"relative/path":{"sha256":"<hex>","size":123}}}`; файлы лежат в
`<prefix>/objects/<sha256>` в заданном бакете. В dataset включаются
`dataset_info.json` и используемые им файлы. Runtime проверяет хеши, потоково
загружает файлы, запрещает обход каталогов и symlink. Пути модели/данных, метод,
интервал сохранения и безопасные настройки задаёт runtime. Передавайте только
проверенные safetensors; remote code отключён. Проверка персональных данных и
допуск итоговой модели остаются частью процесса каталога/заявок, обучение не
выдаёт автоматическое разрешение на прод.

## Kueue, топология и RDMA

TrainJob создаётся с `suspend=true`. Дальше этим полем владеет Kueue: reconciler
не принуждает admission и не вытесняет уже допущенное задание повторным apply.
Это явное исключение из SSA для производных объектов. Завершённое задание не
запускается повторно при исчезновении удалённого TrainJob. Размещение сохраняется
до удалённых побочных действий; при смене ComputePlane сначала восстановите
исходное размещение, чтобы корректно завершить/удалить задание.

`fabric.topologyKey` — обязательный уровень одного IB/RoCE-блока в Topology,
на которую ссылается ResourceFlavor. Пример: `contrib/nvidia/topology.yaml`.
`resourceName` запрашивает NIC у RDMA device plugin; HCA, интерфейс и GID задают
NCCL. Для RoCE/SR-IOV поле `networkAttachment` выбирает заранее созданную
Multus NAD только в namespace нагрузки и запрашивает заданное имя интерфейса.
Включаются `NCCL_IB_DISABLE=0`, `NCCL_NET=IB` (без тихого перехода на sockets)
и `NCCL_NET_GDR_LEVEL=SYS`; без fabric
явно устанавливается `NCCL_IB_DISABLE=1`. Privileged, hostNetwork и hostPath не
используются. Драйверы, memlock, устройства NIC и изоляцию дополнительной сети
настраивает оператор и подтверждает аппаратной проверкой.

NetworkPolicy разрешает только участников задания, DNS и CIDR/порт хранилища из
`core.Options.ModelBucketCIDRs/ModelBucketPort`. Эти диапазоны должны включать
хранилище checkpoint и входных данных. Без них запуск запрещён. Доступа ко всему
Интернету нет. Изоляция дополнительной RDMA-сети проверяется отдельно: обычная
NetworkPolicy относится к основной pod-сети.

## Контрольные точки и возобновление

Callback собирает RNG-состояния всех процессов, сохраняет модель, optimizer и
scheduler в S3, а `latest.json` публикует только после завершения всех загрузок.
Префикс: `<namespace арендатора>/<UID AITrainingJob>`. Прерванная загрузка не
заменяет последнюю завершённую контрольную точку. Каждый узел восстанавливает
и проверяет её до обучения. Ошибка доступа, сети или контрольной суммы завершает
попытку, а не запускает обучение заново с нуля. После последнего успешного commit
потеря — не более `saveSteps` шагов; незавершённая загрузка не считается commit.
Версионирование и retention S3 защищают от удаления и изменения владельцем бакета.

Kueue возобновляет тот же TrainJob после вытеснения. Пользовательская остановка
или UsagePolicy удаляет TrainJob, ожидает удаления потомков, включая finalizer
учёта; возобновление создаёт новую запись очереди с прежним S3-префиксом. При
удалении AITrainingJob удаляются runtime и NetworkPolicy, а S3 остаётся для аудита;
очистку выполняет политика хранения бакета. Поддерживаются DDP LoRA/full;
шардированные FSDP/DeepSpeed checkpoint явно запрещены.

## NIM

У `InferenceEndpoint` задайте `backend: nim` и `nim` с образом по digest,
64-символьным hex ID профиля, `ngcSecretRef: {name, key}` и `imagePullSecret`.
Нужны GPU и одобренная safetensors-модель каталога. Secret ключа NGC и Docker
pull Secret существуют в namespace нагрузки. Используются обычные проверки
одобрения/отзыва, ревизии, HTTPS relay шлюза, NetworkPolicy, пробуждение из нуля,
meter admission и метки учёта.

NIM получает проверенный `/models/base`, `NIM_MODEL_PROFILE`, имя модели шлюза,
ключ через `secretKeyRef`, writable cache и probe `/v1/health/ready`. Загрузка
других весов и remote code запрещены. Для профилей с готовыми движками необходимые
одобренные артефакты должны находиться в каталоге/зеркале. Контейнеры и лицензии
NVIDIA предоставляет банк; репозиторий их не распространяет.

## MIG, time-slicing и панели

Примеры классов и настройки device plugin — в `contrib/nvidia/`. MIG использует
`nvidia.com/mig-<profile>`; time-slicing — только `nvidia.com/gpu.shared`,
`sharingReplicas` от 2 до 64, `renameByDefault` и `failRequestsGreaterThanOne`.
На pod разрешена одна временная доля. Это контейнерные расширения upstream shim
GPUClass: при переходе на upstream API их нельзя потерять. Создание бюджетов и
ResourceFlavor остаётся у bootstrap-reconciler.

Учёт тарифицирует выделенные единицы класса; для MIG и временных долей нужны
отдельные цены RateCard. RDMA не увеличивает число GPU. Обучение использует
продукт `gpu-pod`, шаблон `llama-factory`, версию `1`; NIM — `inference-endpoint`.

Импортируйте `monitoring/grafana/gpu-tenants.json`. В kube-state-metrics разрешите
pod-метки `ai.aenix.io/tenant`, `managed`, `gpu-class`, включите Kubernetes mapping
DCGM и scrape не реже 30 секунд. Для MIG включите collector
`DCGM_FI_PROF_GR_ENGINE_ACTIVE`: обычный GPU_UTIL недоступен в части MIG-режимов.
Отсутствие метрик не заменяется нулевой загрузкой. Загрузка и доля простоя за 15 минут для
выделенных GPU/MIG связаны с namespace/pod; выделенные единицы показаны отдельно.
Datasource должен сам обеспечивать tenant-изоляцию: переменные Grafana не являются
авторизацией. Не объединяйте кластеры без добавления cluster identity в метрики и
условия join.

DCGM не даёт надёжной загрузки отдельного контейнера при time-slicing. Поэтому
панель отдельно показывает физическую загрузку узла и выделенные доли арендатора;
делить процент загрузки карты на число долей и выдавать за измерение нельзя.
Time-slicing не изолирует память: один shared pool — один доверенный домен.

## Проверка

`tests/e2e/k-training-render.sh` выполняет офлайн-проверки. Численные критерии
K12–K14 и аппаратные проверки — в `tests/scenarios/k-bank.md`. На fake-GPU стенде
используйте digest `Dockerfile.training-smoke`, неизменяемую ConfigMap с непустым
`train.yaml`, S3 Secret и два узла без fabric. `k12-training.py` принимает явные
контексты управления/нагрузки, проверяет пользовательскую остановку и
деактивацию/вытеснение/повторный admission Workload Kueue, сохраняет JSON-доказательства. Настоящее вытеснение
проверяется конкурирующей приоритетной нагрузкой в выделенной тестовой очереди,
без изменения чужих квот. `k13-nim.py` требует готового лицензированного эндпоинта,
`k14-metrics.py` проверяет метрики выделенных единиц.

Fake GPU подтверждает только управление. RDMA/GPUDirect, физическая MIG-изоляция,
исполнение NIM и сходимость обучения должны пройти аппаратный probe до GA.
Ссылки на первичную документацию приведены в [английской версии](training.md).
