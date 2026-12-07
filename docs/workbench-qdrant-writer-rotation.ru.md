# Ротация writer key Qdrant

`tests/e2e/workbench_qdrant_writer_rotation.py` проверяет право записи
**настоящими PUT-запросами** и сохранение reader-доступа. Используйте только
утверждённую одноразовую коллекцию `workbench_e2e_*`, никогда production data.
Повторяется идентичный upsert одной существующей публичной fixture-точки:
vector, payload, ACL groups и исходный ACL-check timestamp не меняются. Коллекции
не создаются/удаляются, добавление/удаление точек не запланировано. На время
проверки остановите остальные ingestion и изменения fixture.

Основа config — [reader rotation](workbench-qdrant-rotation.ru.md), но
`old_key_file`/`new_key_file` содержат writer keys. Добавьте `reader_key_file`
для неизменного reader key и `proof_point_id` — существующий канонический UUID.
Все три ключа различаются. Fixture содержит 1–100 точек с точным публичным текстом
recovery fixture и корректным ACL/payload. Вектор proof point строго `[1, 0, ...]`
нужной размерности: повторная Cosine-нормализация не должна создавать drift.

```sh
python3 tests/e2e/workbench_qdrant_writer_rotation.py --config /secure/writer-rotation.json
```

Перед каждой writer-проверкой считывается полный reader snapshot. Затем проверяются
четыре read-маршрута writer-ключом и выполняется идентичный PUT с
`wait=true&ordering=strong`. Право записи подтверждает только HTTP 200, `status=ok`,
`result.status=completed` и неотрицательный integer operation ID. Асинхронного
acknowledgement недостаточно. [Семантика upsert](https://api.qdrant.tech/api-reference/points/upsert-points).

После baseline (старый writer работает, новый отклоняется) выполните утверждённую
GitOps-ротацию: новый versioned Secret с новым `api-key` и неизменным
`read-only-api-key`, смена `qdrant.apiKeySecret`, отдельного provider
`KnowledgeRuntime.writeKeySecret` для ingestion. `readKeySecret` и TLS identities
не меняются. Контролируйте chart/worker rollout; ingestion для frozen-data drill
остаётся остановленным до финального успеха и сходимости конфигурации. Сохраните
версии Secrets, Flux/Helm, Pod/worker revisions и approval evidence. Старые Secret
objects удаляются только по утверждённой retention/rollback policy.

Порог: 900 с, минимум два здоровых peer на серию, максимум один restart менее
60 с, затем две полные серии на всех трёх peers. Новый writer читает и завершает
PUT; старый получает явные 401/403 на четырёх reads **и PUT**. Неизменный reader
продолжает читать совпадающие данные. Reader-only новый ключ не проходит; отказ
reader или изменение ACL/data/identity останавливает проверку до следующих
proof writes. Outage/503 не доказывают отзыв. Максимум 1 200 попыток PUT;
attempted и positively completed writes считаются отдельно, неоднозначные
transport outcomes входят в attempts. Вывод не содержит ключей, ID или payload.

Это синтетическая проверка авторизации, не production write availability,
crash durability, snapshot/restore, TLS или KMS rotation. Обычные ingestion workers
не вызываются, ACL timestamps не обновляются, запрет записи reader не доказывается.
Live AppCluster execution остаётся NOT RUN без fixture.
