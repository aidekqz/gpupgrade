# Переход с Greenplum 6.30 на Cloudberry через gpupgrade

Дата: 2026-11-19.

Инструкция подготовлена по исходникам gpupgrade в текущем проекте. Установленный бинарный файл, сборки Greenplum и Cloudberry и состояние кластеров не проверялись. Команды ниже выполняет оператор на coordinator исходного кластера от владельца БД, обычно `gpadmin`.

## Совместимость

В этой версии кода проверка версий разрешает Greenplum 6.x → Cloudberry 2.1.0+: см. [allowed_gpdb_versions.go](../greenplum/allowed_gpdb_versions.go). В коде также есть адаптация под Cloudberry, включая `cloudberry-env.sh` и создание расширения `gp_toolkit`. Таблица совместимости в README проекта устарела.

Прохождение проверки версий не гарантирует совместимость конкретных сборок, расширений и данных. До рабочего перехода выполните пробный прогон на копии кластера и подготовьте проверенную резервную копию.

Официальная [инструкция Cloudberry по миграции](https://cloudberry.apache.org/docs/next/sys-admin/migration-and-upgrade/) описывает другой путь — через `cbcopy`. Здесь описана последовательность для локальной реализации gpupgrade.

## 1. Подготовка

- Исходный Greenplum 6.30 должен работать, все сегменты должны быть исправны.
- Cloudberry должен быть установлен на всех узлах по одинаковому пути, вместе с необходимыми расширениями и библиотеками.
- На всех узлах должна быть установлена одинаковая сборка gpupgrade из этих исходников.
- Должны работать SSH без пароля между узлами и сетевой доступ для процессов gpupgrade.
- Нужны свободные порты для временного кластера. По умолчанию используется диапазон `50432-65535`, порт hub — `7527`, agent — `6416`.
- Для первого запуска используйте режим `copy`. Нужен запас места под копию данных; стандартная проверка этого режима требует долю свободного места не менее `0.6` на каждом узле. Этот порог не заменяет расчёт фактического объёма копии.

`~/tmp/sources/gpdb` — каталог исходников. Параметр `--source-gphome` должен указывать на каталог установки Greenplum, содержащий `bin/postgres` и `greenplum_path.sh`. Аналогично `--target-gphome` указывает на установленный Cloudberry. Самостоятельно создавать целевой кластер через `gpinitsystem` не нужно.

В Bash замените пути и порт ниже фактическими значениями:

```bash
export SOURCE_GPHOME=/opt/greenplum-db-6
export TARGET_GPHOME=/usr/cloudberry-db/
export GPUPGRADE_SRC="/usr/bin"

source "$SOURCE_GPHOME/greenplum_path.sh"
export MASTER_DATA_DIRECTORY="/var/lib/greenplum/data1/master/gpseg-1"
export PGPORT=5432

command -v gpupgrade
gpupgrade --version
"$SOURCE_GPHOME/bin/postgres" --gp-version
"$TARGET_GPHOME/bin/postgres" --gp-version

gpstate -s
psql -X -d postgres -c 'SELECT version();'
psql -X -d postgres -c \
  'SELECT dbid, content, role, preferred_role, mode, status, hostname, port, datadir
   FROM gp_segment_configuration ORDER BY content, role;'
```

Если команды выполняются на другом сервере, задайте `GPUPGRADE_SRC` как путь к копии этих исходников на этом сервере. Сохраните исходные значения `MASTER_DATA_DIRECTORY` и `PGPORT` для диагностики и отката.

## 2. Initialize: подготовка и проверки

Для установки из исходников явно укажите каталог migration scripts:

```bash
gpupgrade initialize \
  --source-gphome "$SOURCE_GPHOME" \
  --target-gphome "$TARGET_GPHOME" \
  --source-master-port "$PGPORT" \
  --mode copy \
  --seed-dir "$GPUPGRADE_SRC/data-migration-scripts" \
  --verbose

# Y
# a
# n
# Y
```

Этап создаёт временный целевой кластер и запускает проверки `pg_upgrade`. Исходный кластер пока может работать, но migration scripts могут менять его объекты: изучайте предлагаемые SQL и сообщения перед подтверждением. Изменение схемы после генерации скриптов может сделать их неактуальными.

`--seed-dir` — скрытый флаг, имеющийся в этой реализации. Не смешивайте приведённый вариант с `--file`: CLI запрещает сочетать `--file` с большинством других параметров.

Для первого запуска не используйте `--non-interactive`: в этой реализации он пропускает интерактивное применение migration scripts. Не отключайте проверки версий и `pg_upgrade`.

При ошибке изучите логи, исправьте причину и повторите ту же команду. Не переходите к `execute`, пока `initialize` не завершится успешно.

## 3. Execute: начало простоя

Остановите приложения, загрузки и планировщики, отключите клиентские подключения к исходному кластеру. С этого момента начинается простой.

```bash
gpupgrade execute --verbose
```

По умолчанию `execute` останавливает исходный кластер в режиме `smart`. Если для остановки исходного master и сегментов нужен режим `fast`, выберите его при запуске:

```bash
gpupgrade execute --verbose --fast-shutdown
```

Для использования флага обновите CLI и убедитесь, что hub запущен из новой версии. С этим флагом hub вызовет `gpstop -a -M fast -d <source-master-datadir>`. Режим `fast` завершает подключения и откатывает незавершённые транзакции. До остановки `execute` проверяет подключения. В GP 6 даже idle-сессия приведёт к ошибке проверки.

После остановки gpupgrade обновит coordinator и primary-сегменты и запустит Cloudberry на временных портах.

## 4. Проверка до finalize

В отдельной оболочке задайте `TARGET_GPHOME` и подключитесь к временному целевому кластеру:

```bash
export TARGET_GPHOME=/actual/path/to/cloudberry
source "$TARGET_GPHOME/cloudberry-env.sh"
export MASTER_DATA_DIRECTORY="$(gpupgrade config show --target-datadir)"
export PGPORT="$(gpupgrade config show --target-port)"

psql -X -d postgres -c 'SELECT version();'
gpstate -s
```

Проверьте наличие баз и расширений, ключевые таблицы, число строк и рабочие SELECT-запросы. Зеркала и standby обновляются на этапе `finalize`.

До решения о завершении не подключайте приложения на запись: при откате изменения целевого кластера потеряются.

## 5. Откат, если результат не устраивает

До начала `finalize` закройте подключения к целевому кластеру и выполните:

```bash
gpupgrade revert --verbose
```

Следуйте подсказкам по migration scripts фазы `revert`. После завершения восстановите окружение исходного кластера по выводу команды и проверьте его состояние.

В режиме `copy` откат после `execute` доступен и без зеркал. В режиме `link` без полного набора зеркал и standby откат после начала `execute` недоступен.

## 6. Finalize: завершение перехода

Выполняйте только после успешной проверки целевого кластера. Закройте проверочные подключения:

```bash
gpupgrade finalize --verbose
```

После начала `finalize` рассчитывать на `gpupgrade revert` уже нельзя. Этот этап обновляет зеркала и standby, возвращает исходные порты и переименовывает каталоги.

Выполните финальные migration scripts по подсказкам и согласитесь на сбор статистики. Если отложили сбор статистики, после настройки окончательного окружения выполните:

```bash
vacuumdb --all --analyze-in-stages
```

После `finalize` откройте новую оболочку и установите окружение по путям и порту из финального вывода команды. Временный `MASTER_DATA_DIRECTORY` из этапа проверки больше не подходит.

Обновите окружение сервисов на Cloudberry, проверьте `gpstate -s` и рабочие запросы, затем включайте приложения. Старые каталоги данных и резервную копию сохраняйте до проверки результата. Не запускайте старый и новый кластер одновременно на одинаковых портах.

## Логи и диагностика

Логи находятся на каждом узле:

```text
~/gpAdminLogs/gpupgrade/
~/gpAdminLogs/gpupgrade/pg_upgrade/
~/gpAdminLogs/
```

После `finalize` каталог логов gpupgrade архивируется; точный путь печатается в выводе команды. При ошибке определите упавший подэтап, узел и утилиту, затем изучите соответствующий лог. Не удаляйте состояние gpupgrade или каталоги данных вручную для повторного запуска.

## Основания в исходниках

- [Проверка версий](../greenplum/allowed_gpdb_versions.go).
- [Параметры initialize](../cli/commands/initialize.go).
- [Шаблон конфигурации](../gpupgrade_config).
- [Migration scripts](../data-migration-scripts/README.md).
- [Сообщения по завершении этапов](../cli/commands/completed_text.go).
- [Finalize и сбор статистики](../cli/commands/finalize.go).
