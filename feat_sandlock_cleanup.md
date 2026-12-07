# feat/sandlock — список к очистке

Что удалить из репозитория после того, как сервис пройдёт проверки из [feat_sandlock_testing.md](feat_sandlock_testing.md). Это этап 7 из [feat_sandlock.md](feat_sandlock.md), расписанный по файлам.

Правило: удаляется всё, что сервис физически не использует или что заменено другим механизмом. Код «на будущее» не остаётся: его можно взять из ветки `orig-n8n-sandbox`.

## Состояние на 2026-12-08

| Блок | Состояние |
| --- | --- |
| 1. Тома | Сделано, `0dd6609` |
| 2. Code-песочницы | Перенесены на sandlock с рантаймом `n8n-js` (раздел 12 ТЗ) |
| 3. Postgres | Сделано, `d1996d9` |
| 4. gRPC, mTLS, protobuf | Сделано, `d16bca7` |
| 5. Реестр раннеров, placement, cordon, scaler | Сделано, `5228a4d` |
| 6. Остатки раннера | Сделано, `bb0c0bb` |
| 7. e2e и smoke | Сделано: `e2e/run.sh` на `docker compose`, спеки изоляции, рестарта и code-песочниц |
| 8. Документация | Сделано: `docs/` описывает только текущий сервис |
| 9. SDK (типы томов) | Не делаем: сервис принимает необязательные тома, типы SDK остаются совместимыми с upstream |

Результаты проверки после очистки — в разделе 12 [feat_sandlock.md](feat_sandlock.md). Разделы ниже описывают блоки так, как они планировались.

## Объём

В репозитории около 59 000 строк Go. После очистки останется примерно 30 000.

| Блок | Строк | Чем заменено |
| --- | --- | --- |
| 1. Тома | ~13 500 | Ничем: функции нет |
| 2. Code-песочницы | ~6 000 | Ничем: функции нет |
| 3. Postgres | ~1 800 | SQLite |
| 4. gRPC, mTLS, protobuf | ~5 500 | Вызов рантайма внутри процесса |
| 5. Реестр раннеров, placement, cordon, scaler | ~3 500 | Один рантайм в процессе |
| 6. Остатки раннера как отдельного сервиса | ~1 000 | `cmd/sandbox-service` |
| 7. e2e и smoke | ~5 900 | Новая обвязка под один контейнер |
| 8. Документация | ~1 950 | `docs/sandlock.md` |
| 9. SDK | ~600 | — |

## Порядок и проверка

Блоки идут в порядке номеров: каждый следующий проще после предыдущего. После каждого блока на Linux-хосте:

```bash
make fmt-check && make vet && make test
make lint LINT_BASE=orig-n8n-sandbox
make docker && make up && make smoke    # после блока 7
```

Каждый блок — отдельный коммит. Удалённые тесты не считаются потерей покрытия, если удалена сама функция; тесты оставшихся функций должны проходить без правок их ожиданий.

## Блок 1. Тома

Решение принято: удаляем полностью. Вместо томов каждая песочница всегда читает общий каталог `/shared` (`SANDBOX_SANDLOCK_SHARED_DIR`) — уже сделано.

Create с томами рантайм уже отклоняет. Удаляется вся подсистема: публикация, хранилище объектов, сборка ext4-образов, монтирование в демоне.

Удалить целиком:

- `internal/api/volumes/`
- `internal/api/volumestore/` (включая `storepb/`)
- `internal/volume/`
- `internal/daemon/volumebuild/`
- `internal/daemon/volumedrives/`
- `internal/daemon/volume_mount.go`, `volume_mount_test.go`
- `internal/api/handlers_volume_objects.go`, `handlers_volume_shared.go` и их тесты, `handlers_volume_attach_test.go`
- `internal/api/store/shared_volumes*.go`
- `internal/metrics/shared_volumes.go`
- `internal/runner/grpc_volume_build.go` и тест
- `internal/runner/runtime/volume.go` и тест
- `proto/volumestore/`
- `docs/volume-store-helper.md`

Править:

| Файл | Что убрать |
| --- | --- |
| `internal/runner/runtime/runtime.go` | `Volumes` в `CreateOptions`, `VolumesLeftOut`, `ErrVolumesUnsupported`, `DiskReserver`, `VolumeCache`, `VolumeAttacher`, `VolumeBuilder`, `VolumeBuildError`, `DiskFloorPercent` |
| `internal/runner/runtime/sandlock/runtime.go` | Проверку `opts.Volumes` |
| `internal/api/handlers.go` | Поле `volumes` в запросе и ответе create, `writeVolumeError`, `attacher` |
| `internal/api/gateway.go` | `RouterOption` для томов переносится: `WithRunnerTransport` остаётся, `WithSharedVolumes` и маршруты томов уходят |
| `internal/api/middleware_auth.go` | Роль volume-publisher |
| `internal/api/middleware_logging.go` | Поля лога про тома |
| `internal/api/config/config.go` | Всё `Volume*`, `loadVolumeStore`, `loadVolumeBuild`, `VolumePublisherKeys` |
| `internal/api/store/sqlite.go`, `migrations_sqlite.go` | Таблицы shared volumes (новая миграция, которая их удаляет) |
| `internal/runner/config/config.go` | `VolumeCacheDir`, `VolumeCacheMaxBytes`, `VolumeFetchTimeout` |
| `internal/metrics/metrics.go` | Метрики томов и кэша |
| `internal/daemon/daemon.go` | `volumes`, `volumesClaimed`, `dropRoot`, `readyToServe`, маршрут `POST /volumes/mount` |
| `cmd/daemon/main.go` | Режим сборки тома (`buildVolume`) |

Уходят переменные: `SANDBOX_API_VOLUME_*`, `SANDBOX_API_VOLUME_PUBLISHER_KEYS`, `SANDBOX_RUNNER_VOLUME_*`.

Из `docs/API.md`: раздел про тома, поле `volumes` в create.

## Блок 2. Code-песочницы

Решение принято: **не удаляем, а переносим на sandlock.** API `/code/sandboxes` остаётся; задачи выполняют наши рантаймы на Node и Python из образа.

Что сделать вместо удаления:

- `code-daemon` запускается под sandlock так же, как `sandbox-daemon`: unix-сокет, токен, свой каталог, сеть всегда закрыта;
- «создать песочницу» только записывает её; каталог и процесс появляются при первой задаче;
- рантаймы `n8n-js` и `n8n-python` пишем сами по протоколу `code-daemon` (управление по fd 3: `ready`, `start`, `cancel`, `done`, `error`; вход `in/task.json`, выход `out/result.json`). Образец — заглушка `e2e/code-runtime/runtime.cjs` в ветке `orig-n8n-sandbox`;
- формат `task.json` и `result.json` определяет n8n, в этом репозитории его нет. Его надо снять с живого n8n (записать тело первой задачи) и подогнать рантаймы под него.

Список ниже — на случай, если от code-песочниц всё же откажемся. Иначе из него выполняется только чистка неиспользуемого.

Удалить целиком (только при отказе от функции):

- `internal/codedaemon/`
- `internal/codetask/`
- `cmd/code-daemon/`
- `internal/api/handlers_code.go`, `handlers_code_delete.go`, `handlers_code_proxy.go` и их тесты, `handlers_kind_test.go`
- `internal/runner/runtime/code.go` и тест
- `internal/runner/task_proxy_test.go`

Править:

| Файл | Что убрать |
| --- | --- |
| `internal/runner/runtime/runtime.go` | `CodeOpts`, `CodeOptions`, `ErrCodeSandboxesUnsupported` |
| `internal/runner/runtime/sandlock/runtime.go` | Проверку `opts.CodeOpts` |
| `internal/runner/proxy.go`, `server.go` | `TaskProxyHandler`, `DeleteTaskHandler`, маршруты `/tasks` |
| `internal/runner/grpc_control.go` | `checkCodeOptions` |
| `internal/runner/config/config.go` | `CodeSandboxesEnabled`, `CodeCPUPercent`, `CodeMaxMemoryMB`, `MaxTaskInputBytes`, `loadCode` |
| `internal/api/gateway.go` | Маршруты `/code/sandboxes` |
| `internal/api/config/config.go` | `CodeSandboxesEnabled`, `MaxTaskInputBytes` |
| `internal/api/store/store.go`, `sqlite_sandboxes.go` | Вид песочницы (`Kind`), имя code-песочницы, `GetCodeSandbox*`, `ListCodeSandboxesByName`; `GetAnyKind` и `GetGeneralSandbox` сливаются в один `Get` |
| `internal/sandboxproxy/early_reply.go` | Проверить: используется только загрузкой задач — тогда удалить |
| `.golangci.yml` | Упоминания `internal/codedaemon` |

Уходят переменные: `SANDBOX_API_CODE_SANDBOXES_ENABLED`, `SANDBOX_API_MAX_TASK_INPUT_BYTES`, `SANDBOX_RUNNER_CODE_*`, `SANDBOX_RUNNER_MAX_TASK_INPUT_BYTES`, `CODE_DAEMON_*`.

Из `docs/API.md`: раздел `/code/sandboxes`.

## Блок 3. Postgres

Сервис уже отказывается стартовать с `SANDBOX_API_STORE=postgres`.

Удалить целиком:

- `internal/api/store/postgres*.go`, `migrations_postgres.go`, `*_postgres_integration_test.go`
- `internal/api/registry/postgres.go`, `postgres_integration_test.go`
- `internal/api/store/sql_dialect.go` (если после удаления остаётся один диалект)

Править:

| Файл | Что убрать |
| --- | --- |
| `internal/api/config/config.go` | `Store`, `StorePostgres`, `PostgresConfig`, `SQLiteWAL` остаётся |
| `internal/api/store/store.go` | `Backend()` |
| `internal/api/ttl.go` | `sweepLockDB`, advisory lock лидера |
| `cmd/sandbox-service/main.go` | Проверку `cfg.Store` |
| `go.mod` | `github.com/jackc/pgx/v5` |

Уходят переменные: `SANDBOX_API_STORE`, `SANDBOX_API_POSTGRES_*`.

## Блок 4. gRPC, mTLS, protobuf

API вызывает рантайм внутри процесса, но через типы `pb` и обёртку `runnerctl`, а ошибки передаются как gRPC-статусы.

Сделать: интерфейс управления рантаймом на обычных Go-типах (create, stop, delete) и ошибках (`ErrCapacityExhausted`, `ErrSandboxNotFound`), которым API пользуется напрямую.

Удалить целиком:

- `internal/api/grpc/` (`pb/`)
- `internal/grpctls/`
- `internal/api/runnerctl/`
- `proto/`
- `internal/runner/grpc_control.go` и тесты — логика проверки опций переезжает в новый интерфейс
- `internal/runner/middleware_auth.go`, `mtls_test.go`
- `internal/api/runnertls_test.go`, `handlers_proxy_redirect_test.go` (если проверяет только TLS)

Править:

| Файл | Что убрать |
| --- | --- |
| `internal/api/handlers.go` | `newRunnerTransport`, `runnerControlTLS`, проверку схемы в `runnerTarget`, заголовок `X-Api-Key` для раннера, `grpctls.NotePeer` |
| `internal/api/ttl.go`, `placement.go` | Вызовы `runnerctl.*` → новый интерфейс |
| `internal/api/config/config.go` | `GRPCListenAddr`, `RegistrationToken`, все `GRPC*` и `RunnerControlGRPC*`, `RunnerAPIKey`, `HeartbeatGrace`, `LocalRunner`, `LoadAPI` и `LoadLocalAPI` сливаются в один загрузчик |
| `internal/runner/config/config.go` | `APIKeys`, `APIGRPCAddr`, `RegistrationToken`, `RunnerID`, `RunnerHTTPBaseURL`, все `GRPC*` и `ControlGRPC*`, `ListenAddr`, `Local`, `Load` и `LoadLocal` сливаются |
| `internal/runner/server.go` | Ветку с `AuthMiddleware` |
| `internal/metrics/` | `SetTLSCertificateExpiry` и метрику сертификатов |
| `go.mod` | `google.golang.org/grpc`, `google.golang.org/protobuf`, `genproto` |
| `AGENTS.md` | Абзац про `*.pb.go` |

Уходят переменные: все `*_GRPC_*`, `*_TLS_*`, `SANDBOX_API_RUNNER_REGISTRATION_TOKEN`, `SANDBOX_API_RUNNER_API_KEY`, `SANDBOX_API_RUNNER_HEARTBEAT_GRACE`, `SANDBOX_RUNNER_API_KEYS`, `SANDBOX_RUNNER_REGISTRATION_*`, `SANDBOX_RUNNER_ID`, `SANDBOX_RUNNER_HTTP_BASE_URL`, `SANDBOX_RUNNER_LISTEN_ADDR`, `SANDBOX_RUNNER_CONTROL_GRPC_*`.

Отдельное решение внутри блока: оставить ли HTTP-прокси API → раннер через `internal/inprocess` или вызывать обработчик раннера напрямую. Прокси сохраняет поведение стриминга без переписывания; предлагаю оставить.

## Блок 5. Реестр раннеров, placement, cordon, scaler

Раннер один и живёт в процессе. Сейчас он «регистрируется» в реестре фиктивным heartbeat раз в 5 секунд.

Удалить целиком:

- `internal/api/registry/`
- `internal/runner/cordon/`
- `internal/api/placement.go` и тест
- `internal/api/handlers_runners.go`, `handlers_scaler.go`, `handlers_cordon_test.go` и их тесты

Править:

| Файл | Что убрать |
| --- | --- |
| `internal/api/handlers.go` | Выбор раннера при create, `runnerCordoned`, `deleteStoppedOnCordonedRunner`, `reapSandboxIfRunnerGone` |
| `internal/api/ttl.go` | Реап песочниц пропавшего раннера (`GoneLongEnough`, `OrphanReapBuffer`) |
| `internal/api/store/` | Колонки `runner_id`, `runner_http_base`, `runner_control_grpc_addr` (миграция) |
| `internal/api/middleware_auth.go` | Роль scaler |
| `internal/api/gateway.go` | Маршруты `/admin/runners`, `/admin/scaler` |
| `internal/api/config/config.go` | `ScalerKeys`, `ScalerURL`, `OrphanReapBuffer` |
| `cmd/sandbox-service/main.go` | `registerLocalRunner`, heartbeat, константы `localRunner*` |
| `internal/metrics/` | `SetRunnersRegistered`, метрики placement и cordon |

Уходят переменные: `SANDBOX_API_SCALER_KEYS`, `SANDBOX_API_SCALER_URL`, `SANDBOX_API_ORPHAN_REAP_BUFFER`.

Из `docs/API.md`: `/admin/runners`, cordon, `/admin/scaler`.

Остаётся: tenants, tenant-ключи, provisioner-ключи, квоты.

## Блок 6. Остатки раннера как отдельного сервиса

После блоков 4 и 5 от пакета `internal/runner` остаются прокси в демон и лимиты. Отдельное решение: слить `internal/runner` в `internal/api` или оставить как слой. Предлагаю оставить слой и только убрать лишнее.

Править:

| Файл | Что убрать |
| --- | --- |
| `internal/runner/server.go` | `/livez`, `/readyz`, `/metrics` раннера: наружу он не слушает |
| `internal/metrics/` | Отдельный реестр раннера сливается с реестром API, чтобы метрики раннера попадали в `/metrics` |
| `internal/runner/config/config.go` | `MetricsEnabled`, `LogLevel` раннера → берутся из настроек API |
| `internal/runner/runtime/runtime.go` | `SandboxInfo.IP`, `ErrSandboxNetworkUnavailable`, комментарии про Docker и Firecracker |
| `internal/daemon/user.go` | `PrepareSandboxUser`, ветки для root: демон никогда не запускается от root |
| `internal/daemon/daemon.go` | `euid`, `runsAsRoot` |

Уходят переменные: `SANDBOX_RUNNER_METRICS_ENABLED`, `SANDBOX_RUNNER_LOG_LEVEL`.

Переименование `SANDBOX_RUNNER_*` в `SANDBOX_*` — не в этом списке: это ломает совместимость конфигурации, решается отдельно.

## Блок 7. e2e и smoke

Обвязка запускает API и раннер через `docker run` и не работает.

Удалить:

- `e2e/run.sh`, `e2e/lib/common.sh`
- В `e2e/tests/helpers.ts`: вызовы `docker` CLI, `go run ./cmd/e2e-runnerctl`, переменные `E2E_RUNNER_*`, `E2E_TLS_DIR`
- `e2e/tests/tags.ts` и теги `DOCKER_ONLY`, `FIRECRACKER_ONLY` в оставшихся спеках
- Спеки: `metrics-runner.spec.ts`, `metrics-runner-stop-wake.spec.ts` (переписать под общий `/metrics` или удалить), `runner-restart.spec.ts` (заменить на рестарт сервиса), `resilience.spec.ts` (часть про остановленный раннер)
- Из `scripts/smoke-sandbox.sh`: проверки томов, часов, Kubernetes; `scripts/smoke-sandbox.env.example` привести к одному ключу

Оставить и починить: `sandbox-api`, `sandbox-packages`, `file-exec-consistency`, `resumable-exec`, `request-limits`, `provisioner-key`, `sandbox-stop-wake`, `sandbox-idle-ttl`, `sandbox-ephemeral`, `sandbox-create-disconnect`, `network-isolation`, `sandbox-capabilities`, `metrics-api`. В них поправить ожидания про `/home/user` в выводе команд.

Написать заново: `e2e/run.sh` на `docker compose up` и спек изоляции по таблицам 6 и 7 гайда тестирования.

## Блок 8. Документация

| Файл | Действие |
| --- | --- |
| `docs/architecture.md` | Удалить: заменён `docs/sandlock.md` |
| `docs/security-model.md` | Удалить; нужное про tenants и ключи перенести в `docs/sandlock.md` |
| `docs/configuration.md` | Переписать: только действующие переменные |
| `docs/limits.md` | Переписать под лимиты sandlock и запросов |
| `docs/observability.md` | Сократить: убрать тома, Firecracker, сертификаты |
| `docs/development.md` | Удалить: заменён `AGENTS.md` и гайдом тестирования |
| `docs/API.md` | Убрать разделы томов, code, scaler, runners |
| `docs/README.md` | Убрать раздел «Not yet updated» |
| `e2e/README.md`, `playground/README.md`, `sdk/README.md` | Убрать упоминания раннеров, томов, mTLS |
| `feat_sandlock*.md` | После приёмки перенести нужное в `docs/`, файлы удалить |

## Блок 9. SDK

SDK — внешний контракт, поэтому отдельно и последним. Методы code-песочниц остаются (блок 2).

- Типы томов: `SandboxVolume`, `SandboxVolumeRequest`, `AttachedSandboxVolume`, `LeftOutSandboxVolume`, поле `volumes`
- Тесты и разделы README для них

Это ломающее изменение SDK: клиент, который вызывает эти методы, перестанет компилироваться. Сейчас он получает ошибку сервера. Перед удалением проверить, вызывает ли их ваша интеграция с n8n.

## Что остаётся после очистки

```text
cmd/sandbox-service, cmd/daemon
internal/api            REST, tenants, ключи, квоты, idle sweeper
internal/api/config, internal/api/store (SQLite)
internal/runner         прокси в демон, лимиты на песочницу
internal/runner/runtime, internal/runner/runtime/sandlock
internal/sandlock       политика и запуск
internal/daemon         exec, файлы, перевод /home/user, токен
internal/inprocess, internal/envvar, internal/limits, internal/logging,
internal/metrics, internal/obs, internal/probes, internal/safetar, internal/sandboxproxy
sdk/, playground/, e2e/, scripts/, sandbox-venv/, sandbox-workspace/
Dockerfile, compose.yaml, Makefile
```

Зависимости Go: `uuid`, `prometheus/client_golang`, `x/sync`, `x/sys`, `modernc.org/sqlite`, `multikernel/sandlock/go`.
