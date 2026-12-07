# Отзыв mTLS-идентичности клиента Qdrant

`tests/e2e/workbench_qdrant_tls_rotation.py` наблюдает утверждённую ротацию на
тестовом кластере из трёх peers. Он не выпускает сертификаты, не меняет Secrets,
не перезапускает Pods и не пишет данные. Fixture и четыре операции чтения те же,
что в [ротации reader key](workbench-qdrant-rotation.ru.md). API-ключ неизменен.
Нужны разные старый/новый клиентские сертификаты с полной цепочкой до root,
приватные ключи и утверждённый server-trust bundle для обеих фаз. Каждый
сертификат уже действителен и должен оставаться действительным минимум 960 с:
истечение срока не считается отзывом.

Общие поля fixture/tenant/knowledge_base/collection/dimensions/points/peers
берутся из reader-key сценария; credential-поля заменяются приведёнными в
[EN-инструкции](workbench-qdrant-tls-rotation.md). Все файлы приватные, обычные и
ограниченные по размеру. При загрузке TLS identity цепочка/ключ передаются
через приватные Linux memfd, закрываемые после разбора OpenSSL; копирования
private key в дисковый временный каталог нет. API key, клиентская identity и
server trust фиксируются на весь прогон: замена projected files их не меняет.
Нужны Python 3.13/OpenSSL и контролируемый Linux stand host с memfd и procfs.

```sh
LC_ALL=C python3 tests/e2e/workbench_qdrant_tls_rotation.py --config /secure/tls-rotation.json
```

Baseline требует успешного чтения всех peers старым клиентом и явного TLS-отказа
новому на каждом маршруте. После baseline-квитанции выполните утверждённую GitOps
последовательность: trust overlap, смена server/peer и ingestion/retrieval/health
client credentials, затем удаление старого клиентского trust. При необходимости
меняйте versioned Secret references и выполняйте rolling restart по одному peer
с учётом TLS reload фактической версии Qdrant. Старый trust удаляется после
перехода всех consumers/peer identities. Сохраняйте DNS SAN, PVC и cluster IDs.
Версии Secrets, issuer/certificate IDs, Flux/Helm revisions, restart/handshake
и approval evidence сохраняются отдельно.

Порог: 900 с всего, минимум два здоровых peer в каждой серии, максимум один
перезапускающийся peer менее 60 с. Затем две полные серии на всех трёх peers:
новый клиент читает неизменные данные, старый получает явный TLS-отказ на всех
четырёх маршрутах. HTTP 401/403 — ошибка API key, не доказательство отзыва TLS.
Ошибки server trust/SAN, истёкшие/ещё недействительные сертификаты и неожиданные
ошибки завершают тест. Transport outage/503 не считаются TLS-отказом. Вывод —
только счётчики и время.

Проверяется отзыв конкретной клиентской identity, а не всех сертификатов CA,
CRL/OCSP, уничтожение private key, отзыв серверного сертификата, storage keys или
непрерывная доступность. Обычное обновление leaf в том же CA, оставляющее старого
клиента разрешённым, не проходит этот gate. Остальные клиенты и peer handshakes
проверяются отдельно. Настоящий локальный mTLS fixture проверяет смену trust в
обе стороны, разделение API key/TLS, строгий server trust и неизменность identity
при замене файлов. Live AppCluster rotation остаётся NOT RUN без fixture.
