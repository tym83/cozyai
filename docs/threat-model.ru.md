# Модель угроз STRIDE

Владелец: команда безопасности платформы. Пересмотр — при изменении границ
доверия, добавлении типов workload и перед банковским выпуском.

Активы: ключи API/worker, модели и подписи, входы инференса, данные, идентичность
арендаторов, учёт стоимости, одобрения моделей, корпоративные CA и доказательства
выпуска. Секреты и содержимое запросов не должны попадать в evidence.

Границы доверия: клиент → ingress/gateway; gateway → workload ingress/engine;
controller → API workload-кластера; worker/meter-agent → HTTPS платформы;
источник модели → scanner/bucket/engine; Git → CI → provenance/registry;
e2e-runner → подписанный пакет; компонент → корпоративный proxy;
SSH/browser/TLS TCP → общий pod-access → exec основного контейнера арендатора;
операторский enrollment → bootstrap/Flux → системные charts workload-кластера.

| STRIDE | Угроза | Механизм / проверка |
|---|---|---|
| Подмена | Чужие ключи, tenant, сертификаты | HMAC-SHA256, tenant/endpoint binding, OIDC/TokenReview, проверка hostname и CA; auth-тесты, K8/K9 |
| Подмена / повышение прав | Terminal другого арендатора или слабый SSH | Tenant/key binding, TokenReview/SAR, точный Origin, UID/revocation, NIST ECDH, AES-CTR/HMAC-SHA256, RSA-SHA2/ECDSA; тесты pod-access; WebSocket SHA-1 запрещён в FIPS |
| Изменение / повышение прав | Подмена cluster credential или bootstrap chart | Точный resolver, operator-owned enrollment, закреплённые revisions, CA/private policy meter-agent; bootstrap-тесты; сторонние chart adapters и права Flux проверяет оператор |
| Изменение | Подмена образа, модели, egress или bundle | Digest, cosign, отдельный SLSA generator, одобрения моделей, общий apply и private-only; K5/K8 |
| Отказ от авторства | Отрицание выпуска или изменение отчёта | GitOps, commit/run identity, матрица, SHA256SUMS, подпись; K20; сроки хранения аудита относятся к K3 |
| Раскрытие | Межтенантный доступ, SSRF, утечка в evidence | Resolver без fallback, токены, NetworkPolicy, запрет redirect, явный список файлов; тесты изоляции и K20 |
| Отказ в обслуживании | Перерасход, зависшие задания, большие входы | Общие лимиты/бюджеты, lease/timeout, ограничения ресурсов и файлов; gateway/serverless tests |
| Повышение прав | Выход из контейнера, компрометация CI | Non-root, read-only rootfs, seccomp, drop ALL, отсутствие host-доступа; отдельная provenance job; K9/K5 |

Банк отдельно проверяет внутренний адрес ingress, DNS/маршруты, соблюдение
NetworkPolicy со стороны CNI и отсутствие других разрешающих политик.
Администраторы кластера и CA/proxy остаются доверенными. Проверка Go FIPS не
сертифицирует Python/OpenSSL, сторонние движки, Postgres, Valkey, ingress или
ядро. Проверки fake GPU не доказывают работу RDMA/NCCL на реальном оборудовании.
Эти границы должны быть явно приняты при оценке внедрения.

Полная таблица потоков, угроз, механизмов и остаточных рисков:
[English threat model](threat-model.md).

Граница training: контроллер внедряет CA/proxy во вложенный PodSpec
TrainingRuntime, а suspend TrainJob принадлежит только Kueue. Дополнительная
NetworkPolicy с публичным CIDR хранилища отклоняется в private-only. Корень
read-only, workspace/checkpoint и временные каталоги ограничены отдельными
volumes. Checkpoint и веса остаются недоверенными входами ML-движка: provenance
релиза не доказывает безопасность модели. CUDA driver, RDMA-интерфейсы и
upstream training base требуют отдельной квалификации; namespace NetworkPolicy
не защищает трафик дополнительной fabric-сети.
