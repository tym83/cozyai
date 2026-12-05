# Доказательства выпуска и цепочка поставки

Подписанный пакет содержит `artifacts/deployment/platform-{standard,fips}.values.json`
и `meter-agent-{standard,fips}.values.json`, сгенерированные из проверенных OCI
subjects. Helm принимает JSON values. Для банковского выпуска используйте эти
overlays: defaults чарта — development pins, они не выбирают FIPS-образы выпуска.
Overlay также закрепляет downloader, backend proxy и guardrails; Python engines
сохраняют standard-варианты. `runtime-images.json` содержит все27 immutable
references, включая training runtimes и standalone CLI. Validator отвергает
любое расхождение deployment values с проверенными subjects.
`tests/e2e/release-values.sh` выполняет lint/render всех4 profiles; пакет также
содержит манифесты и `render-validation.json` с SHA-256 и числом image references.
Это проверки render установки, а не доказательство live deployment с credentials банка.

После проверки подписи и распаковки применяйте конфигурацию банка и выбранный
overlay, например:

```sh
helm template cozyai charts/cozyai-platform -f bank-values.yaml \
  -f artifacts/deployment/platform-fips.values.json
helm template meter charts/cozyai-meter-agent -f bank-meter-values.yaml \
  -f artifacts/deployment/meter-agent-fips.values.json
```

Overlays выбирают только образы платформы. Credentials, internal ingress,
proxy endpoints, сторонние engines и training jobs задаёт банк. Private mirrors
должны сохранять OCI digests и signatures/attestations; repository locations
нужно переопределять также для вложенных runtime references.

`images.yml` создаёт standard/FIPS-варианты, подписывает OCI digest и вызывает
отдельный SLSA container generator. BuildKit provenance является дополнительным
артефактом, а не механизмом L3. Защита Git/tag, ревью workflow и политика проверки
подписей остаются обязательными организационными условиями оценки SLSA L3.

Для образов собираются CycloneDX, SPDX, результаты сканирования и OpenVEX.
Найденные уязвимости получают `under_investigation`: автоматического заключения
`not_affected` нет. Если сканирование не выявило находок, `.vex.json` содержит
`cozyai.vex-disposition/v1` со статусом `no_findings` и отдельной custom-подписью.
Это не OpenVEX и не гарантия отсутствия уязвимостей: схема OpenVEX требует
непустой список утверждений. Валидатор запрещает пропуск находок и чистый
статус при непустом результате сканирования.
Критические находки блокируют выпуск. SBOM содержит компоненты и лицензии,
но решение о допустимости лицензий принимает банк.

`make evidence RUN_DIR=... EVIDENCE_OUTPUT=...` собирает пакет из `run.json`
и результатов настоящего прогона. Для банковского ключа/KMS укажите
`COSIGN_KEY`; `COSIGN_OFFLINE=1` отключает отправку подписи в публичный журнал
и требует явного ключа. Обязательны K5, K8, K9, K20 со статусом `passed`, commit,
идентификатор прогона, среда и время UTC. Другие сценарии добавляются со своими
`requirement` и `mechanism`. Пропуски, повторы, failed/skipped, пустые файлы,
symlink, выход за каталог и файлы больше 128 MiB отклоняются.

Архив содержит матрицу «требование → механизм → сценарий → артефакт», STRIDE,
SHA256SUMS и результаты. Метаданные tar/gzip детерминированы. Cosign подписывает
весь архив и создаёт Sigstore bundle. Проверять нужно точный workflow/tag и
OIDC issuer либо одобренный публичный ключ банка. Ошибка подписи означает
ошибку всей команды; оставшийся неподписанный архив публиковать нельзя.

Подпись удостоверяет источник и байты, а не истинность утверждений прогона.
Защитите runner, сопоставляйте commit выпуска и тестов, храните первичные
CI-артефакты. Не включайте Secrets, пароли, входы моделей или полные дампы
namespace. Пример схемы и команды проверки: [English reference](release-evidence.md).
