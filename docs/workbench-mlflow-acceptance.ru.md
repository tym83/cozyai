# Проверка подтверждений одобрения MLflow на стенде

Драйвер запускается дважды вокруг настоящего одобрения оператором. Он только читает
версию MLflow, Model, ModelApproval и AEP ChangeRequest; не создаёт кандидата,
заявку, одобрение или promotion. Организация и Model должны иметь имена
`workbench-e2e-*`. Используйте публичные тестовые веса, не данные клиента.

1. Зарегистрируйте числовую версию MLflow: `cozyai.oci` содержит неизменяемую ссылку
   на подписанные тестовые веса, `cozyai.format` — safetensors, GGUF или ONNX.
   Экспортируйте через `workbench-model`, примените GitOps и дождитесь Ready,
   подписи и AI-BOM. Теги/stages MLflow для отрицательной проверки не должны
   самостоятельно создавать ModelApproval.
2. Запустите `draft`: требуется ноль ModelApproval этой модели и пустой
   `status.approvedBy`, несмотря на завершённое сканирование.
3. Подайте экспортированный `model-approve` через AEP; другой человек одобряет
   заявку. Дождитесь Applied и действующего ModelApproval.
4. Запустите `approved`: нужен ровно один непросроченный ModelApproval с digest
   сканера, выключенным remote code и одобрившим, отличным от заявителя. Драйвер
   проверяет связанный ChangeRequest: операцию, организацию, tier, цель, digest,
   Applied и событие того же одобрившего в допустимой временной последовательности.

Формат закрытого JSON (`0600`) приведён в [английской версии](workbench-mlflow-acceptance.md).
Токен лежит в отдельном файле; для второго запуска измените `phase` на `approved`.

```sh
workbench-e2e mlflow --config /secure/mlflow-fixture.json \
  --kubeconfig /secure/auditor.kubeconfig --context fixture-auditor
```

Аудитору нужны GET Model, LIST ModelApproval только в namespace уровня fixture и
GET указанного ChangeRequest в `tenant-workbench-e2e-bank`. Secret и права записи
не нужны. Токен MLflow имеет доступ чтения реестра. HTTPS использует доверенные CA
процесса (`SSL_CERT_FILE` для частного CA); redirects запрещены. Запрос ограничен
15 секундами, вся проверка — 30. Вывод содержит только сценарий, фазу, результат,
тайм-аут и ноль записей; токены, имена моделей и пользователей не печатаются.

Unit-тесты отклоняют устаревшую generation, подмену digest/provenance, самоодобрение,
просрочку, отсутствие подписи/AI-BOM, исполняемый код, неверную или неприменённую
заявку и событие одобрения из будущего. Это fake API, не пройденный живой стенд.
Драйвер покрывает подтверждения одобрения J4; notebook metering, backup/restore
MLflow, подача заявки и promotion проверяются отдельно.
