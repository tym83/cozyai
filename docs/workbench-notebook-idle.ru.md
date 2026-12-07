# Наблюдение размещения и удаления простаивающего notebook

`tests/e2e/workbench_notebook_idle.py` читает один тестовый Pod, назначенный ему
Node и единственный домашний PVC. Запускайте вне notebook с kubeconfig/context
AppCluster организации. Сверьте context со ссылкой AppCluster: имя само по себе
не доказывает размещение. Нужны GET на этот Pod/PVC и Node. Драйвер ничего не
создаёт и не удаляет, не перечисляет другие tenant.

Для каждого GPUClass-профиля запустите тестовый notebook и сохраните утверждённые
GPUClass/profile, digest образа, имя/число GPU-ресурсов, selector, StorageClass и
фактически отрендеренный idle timeout. Формат приватного config (0600) приведён
в [EN-инструкции](workbench-notebook-idle.md); все значения замените данными fixture.

```sh
python3 tests/e2e/workbench_notebook_idle.py --config /secure/notebook-idle.json
```

Начинайте при активном notebook. **После** `placement_verified` завершите работу
kernel, закройте браузер/websocket и остановите probes, создающие активность.
До результата запрещены ручные stop/delete/restart, изменение Pod и fixture.
Таймер начинается до прекращения активности, поэтому порог консервативен.
Запуск наблюдения над уже простаивающим notebook не подтверждает idle SLO.
Сохраните Hub last-activity/culler logs и Kubernetes deletion audit для проверки
порядка событий и причины удаления.

Baseline требует управляемый Ready/Running Pod, заданный digest, точные requests/
limits GPU, совпадение selector и меток готового узла, отключённый automount
service-account token и Bound PVC нужного класса. Нужны два последовательных
наблюдения отсутствия Pod с интервалом 1 с в пределах **idle timeout +120 с**,
при сохранении исходного Bound PVC UID и готовности исходного Node. Подмена или
повторное появление Pod, наблюдаемый failure/eviction, отказ узла, изменение spec,
потеря/подмена PVC, ошибки API и превышение срока завершают тест ошибкой.
Тайм-аут kubectl: 5 с запроса и 10 с процесса. Общий предел с setup: idle +130 с.

Квитанция доказывает наблюдаемые состояния/время, а не причину удаления,
физическое выполнение GPU, реализацию шифрования или billing. Приложите аудит
Hub/culler/delete и доказательства шифрования от storage provider. Ручное удаление
Pod не заменяет idle culling. Для учёта используйте отдельные notebook/meter
драйверы. Live AppCluster прогоны остаются NOT RUN без fixture.
