# feat/sandlock — техническое задание

Статус на 2026-12-08: сервис собран и работает на Linux-хосте (LXC на Proxmox, ядро 6.17, Landlock ABI 7, Docker 29). Очистка по [feat_sandlock_cleanup.md](feat_sandlock_cleanup.md) выполнена. Code-песочницы работают на sandlock с рантаймом `n8n-js`. Автотесты с тегом `sandlock`, e2e и smoke проходят, документация описывает текущий сервис. Результаты — в разделе 12. Подключение n8n: [docs/connect-n8n.md](docs/connect-n8n.md). Осталось: проверка с живым n8n и решение по Python-задачам.

Ветка: `feat/sandlock` (от `orig-n8n-sandbox`, версия upstream `1.17.0`).

## 1. Цель

Форк n8n Sandbox Service, в котором песочница — это не контейнер и не microVM, а дерево процессов под [sandlock](https://github.com/multikernel/sandlock) (Landlock + seccomp-bpf + seccomp user notification). Сервис целиком живёт в **одном контейнере** и поднимается одним `docker compose up` на Linux-хосте.

Что сохраняем:

- клиентский REST API (`docs/API.md`) и TypeScript SDK (`sdk/`, `@n8n/sandbox-client`): песочницы, exec (NDJSON-стрим, resume, delete), файлы, tenants и ключи, idle stop/wake/delete;
- штатный `sandbox-daemon` (`internal/daemon`) как исполнитель exec и файловых операций;
- SQLite-хранилище, метрики Prometheus, лимиты запросов.

От чего отказываемся:

- контейнеры, создаваемые другим контейнером (DinD, Sysbox), локальный registry, отдельный образ песочницы;
- Firecracker (`.ee`), Kubernetes/Helm, Postgres и multi-pod, несколько раннеров, placement, cordon, scaler;
- gRPC и mTLS между API и раннером;
- macOS, arm64;
- CI/CD upstream.

Целевая аудитория: маленькая команда, один сервер. Изоляция слабее, чем у microVM, и это осознанный компромисс (раздел 9).

## 2. Принятые решения

| № | Решение |
| --- | --- |
| R1 | Один контейнер, один Go-процесс. Без Kubernetes. |
| R2 | Реальный корень песочницы — каталог в data-dir (`<data>/sandboxes/<id>/home`), как workspace-слои в air-claw (`internal/tools/workspace_resolver.go`). Chroot и `FSMount` не используем. Контрактный путь `/home/user` — алиас, который бэкенд переводит в реальный (раздел 5.3). |
| R3 | Хост: Linux, ядро 7+, x86_64. Старое ядро или отсутствие Landlock — отказ старта. `AllowDegraded` не используем. |
| R4 | Go-модуль переименовывается в `github.com/mixaill76/n8n-sandlock-service` (нижний регистр, как у `github.com/mixaill76/air-claw`). Upstream подтягивается патчами по необходимости. |
| R5 | sandlock `v0.9.0`, артефакт `sandlock-go-x86_64-unknown-linux-gnu.tar.gz`, SHA256 `215233725956aa66477dc08d1219590435c2a16f857ca848a78a349bdd1823c7` (те же, что в air-claw). |
| R6 | `.github/` удаляется целиком. Новый минимальный CI — отдельная задача после v1. |

## 3. Как устроено сейчас

```text
client ─REST─▶ API (:8080, SQLite) ─gRPC mTLS + HTTPS mTLS─▶ runner (DinD, sysbox-runc)
                                                              └─ docker run n8n-sandbox ─▶ sandbox-daemon (:8081)
```

- `compose.yaml` поднимает `registry`, `sandbox-push`, `api`, `runner-1`, `runner-2`; `compose.tls.yaml` добавляет mTLS; `compose.linux.yaml` — `runtime: sysbox-runc`.
- API не стартует без шести TLS-файлов и `SANDBOX_API_RUNNER_REGISTRATION_TOKEN` (`internal/api/config/config.go`).
- Бэкенд раннера спрятан за интерфейсом `runtime.Runtime` (`internal/runner/runtime/runtime.go`): `Prepare`, `Ready`, `ReadyCh`, `Capacity`, `CreateSandbox`, `GetSandboxInfo`, `DeleteSandbox`, `StopSandbox`, `EnsureSandboxRunning`, `DaemonURL`, `Shutdown`. Реализации: `runtime/docker`, `runtime/firecracker.ee`.
- Раннер проксирует HTTP в демон по `DaemonURL` (`internal/runner/proxy.go`, `exec_proxy.go`) и считает ответы демона недоверенными (`RefuseRedirect`).
- Демон работает с абсолютными путями от `/` (`resolvePath` в `internal/daemon/files.go`) и жёстко задаёт `HOME=/home/user` и `PATH` (`internal/daemon/exec.go`).

Интерфейс `Runtime` — главный шов: sandlock-бэкенд становится его реализацией, две старые удаляются.

## 4. Целевая архитектура

```text
client ─REST (X-Api-Key)─▶ ┌──────────── контейнер sandbox-service (uid 1000, без root) ────────────┐
                           │ sandbox-service (один Go-процесс, cgo + libsandlock_ffi.so)            │
                           │   API handlers ─▶ store (SQLite)                                       │
                           │        │ in-process                                                    │
                           │   runner router ─▶ runtime/sandlock                                    │
                           │        │ sandlock.Popen            │ HTTP по unix-сокету               │
                           │   ┌────▼───────────────────────────▼────┐   ┌──────────────┐           │
                           │   │ песочница A: sandbox-daemon + дети  │   │ песочница B… │           │
                           │   │ Landlock + seccomp, свой каталог    │   │              │           │
                           │   └─────────────────────────────────────┘   └──────────────┘           │
                           │ /var/lib/sandbox (volume): sandbox.db, sandboxes/<id>/{home,run,tmp}   │
                           └────────────────────────────────────────────────────────────────────────┘
```

Принципы:

1. **Одна песочница = один `sandlock.Sandbox`.** В нём запущен `sandbox-daemon`; всё, что демон порождает, наследует те же ограничения. Лимиты памяти и процессов считаются на песочницу целиком.
2. **Демон не меняется по смыслу.** Exec, история событий, фоновые процессы, файловые операции остаются его делом. Меняются транспорт (unix-сокет) и перевод путей.
3. **Один процесс вместо API + раннера.** Код `internal/api` и `internal/runner` сначала соединяется внутри процесса (раздел 5.4), потом упрощается.
4. **Инструменты песочницы запекаются в единственный образ.** Node, Python и шаблон home ставятся в тот же `Dockerfile`, что и сервис.

## 5. Реализация

### 5.1 Пакет `internal/sandlock` (перенос из `sandlock.zip`)

Архив — пакет `internal/userexec` из air-claw. Там модель «один exec = одна песочница», у нас — долгоживущий демон: переносим политику и обвязку, но не путь запуска.

| Из архива | Что делаем |
| --- | --- |
| `sandlock.go`: `sandboxSpec`, `systemReadablePaths`, `deviceNodes`, `envSliceToMap`, `pathWithin`, `pathWithinReal` | Переносим. `ExecConfig` заменяем структурой запуска песочницы. |
| `sandlock_enabled.go`: build-тег `sandlock`, `toSandlockSandbox`, `probe`, `LandlockABI` | Переносим. Probe: запись в свой каталог, отказ в чужом, отказ в сети при `egress=none`. |
| `sandlock_disabled.go` | Переносим: без тега пакет собирается без cgo, `Available() == false`. Нужен, чтобы `make vet/lint/test` работали без `libsandlock_ffi.so`. |
| `policy.go`: `netRules`, `privateRanges`, `loopbackRanges`, `nameservers`, `subtractPrefixes`, `portsExcept`, `formatEndpoint`, `parseMemSize`, `EnsurePrivateDir` | Переносим без зависимости от `air-claw/internal/config`. Диапазоны сводим с `internal/runner/runtime/netpolicy/private_ranges.go` в один источник. |
| `resources.go`, `resources_linux.go` | Переносим: ресурсы контейнера (cgroup v1/v2, affinity) для дефолтов лимитов. |
| `runSandboxStreaming`, `cappedWriter` | Не переносим: вывод команд стримит демон. Для логов самого демона нужен свой ограниченный читатель stdout/stderr. |
| `helper_client.go`, `status.go`, `private_roots.go`, `override_net.go`, `SessionUploadsDir`, `AttachmentRoot`, `DeleteDenied`, `TmpSocketsOnly`, proxy-env, HMAC-`TMPDIR` | Не переносим: специфика air-claw. |
| `*_test.go` | Переносим тесты сетевых правил, вычитания префиксов, ресурсов, probe. |

Правила из опыта air-claw, обязательные и здесь:

- не использовать `sandlock.Confine()`; только `Sandbox.Popen`;
- deny в сети сильнее allow, «дырки» для DNS делаются вычитанием префиксов;
- `connect()` к именованному unix-сокету sandlock проверяет по грантам на запись и не учитывает `FSDenied`: служебные сокеты нельзя класть в пути, доступные чужой песочнице;
- хостовый `/tmp` песочнице не выдаётся;
- версия Go-обёртки в `go.mod` и версия `libsandlock_ffi.so` в `Dockerfile` обязаны совпадать.

### 5.2 Рантайм `internal/runner/runtime/sandlock`

Реализует `runtime.Runtime`. Состояние на диске: `<data>/sandboxes/<id>/{home,run,tmp}` и `meta.json` (egress, лимиты, время создания).

| Метод | Поведение |
| --- | --- |
| `Prepare` | Probe sandlock, проверка шаблона home, сверка каталогов на диске. После этого закрывает `ReadyCh`. |
| `Ready` | Ошибка, если probe не прошёл или шаблон не найден. |
| `Capacity` | `Used` — запущенные, `Stopped` — остановленные, `Total` — `SANDBOX_RUNNER_CAPACITY_TOTAL`. |
| `CreateSandbox` | Создаёт каталог, заполняет home из шаблона, запускает демон, ждёт `GET /healthz` и пробный exec (как `waitForDaemon` в docker-рантайме). Тома и code-опции отклоняет (`ErrVolumesUnsupported`, `ErrCodeSandboxesUnsupported`) до создания чего-либо. Сверх `Total` — `ErrCapacityExhausted`. |
| `StopSandbox` | `Process.Kill()`; sandlock убивает все группы процессов песочницы. Каталог остаётся. |
| `EnsureSandboxRunning` | Если демон не запущен — запускает заново (под `singleflight` на ID). Если демон до этого умер сам, возвращает `WakeResult{Recovered: true}`: клиент получает штатный `409 sandbox_restarted`. |
| `DeleteSandbox` | Kill, затем удаление каталога. Укладывается в `TransitionBudget`, не зависит от отмены вызывающего. |
| `DaemonURL` | Адрес вида `http://<id>.sandbox`; общий `http.Transport` раннера получает `DialContext`, который по ID находит `run/daemon.sock`. `ErrSandboxNotRunning`, если демон не запущен. |
| `Shutdown` | Останавливает все демоны. Каталоги не трогает. |

Наблюдение за падениями: на каждую песочницу горутина с `Process.Wait()`. Выход без запрошенного stop помечает песочницу как упавшую.

Рестарт сервиса: процессы песочниц не переживают родителя. При старте все найденные каталоги считаются остановленными и будятся первым запросом; каталоги без строки в store удаляются. Docker-рантайм при старте удалял все песочницы — здесь файлы переживают рестарт.

Политика sandlock для песочницы:

| Поле `sandlock.Sandbox` | Значение |
| --- | --- |
| `FSReadable` | `/usr /bin /sbin /lib /lib64`, фрагменты `/etc` из `systemReadablePaths`, `/proc` |
| `FSWritable` | `home`, `run`, `tmp` этой песочницы; `/dev/{null,zero,urandom,random,tty,ptmx}` |
| `Cwd` | home песочницы |
| `CleanEnv` + `Env` | `HOME`, `PATH`, `TMPDIR=<sandbox>/tmp`, `SANDBOX_EXEC_*`, `SANDBOX_DAEMON_*`. Окружение сервиса (ключи API) не наследуется. |
| `NetAllow` / `NetDeny` | `egress=public`: `*`, `udp://*` минус private и loopback, с дырками под DNS из `resolv.conf` (`netRules`). `egress=none`: пусто, сети нет вообще, DNS тоже. |
| `NetAllowBind` | Пусто по умолчанию; настраивается переменной. |
| `MaxMemory` | `SANDBOX_RUNNER_DEFAULT_MEMORY_MB` |
| `MaxProcesses` | `SANDBOX_RUNNER_DEFAULT_PIDS_MAX` |
| `MaxCPU`, `CPUCores`, `NumCPUs` | из `SANDBOX_RUNNER_DEFAULT_CPU_PERCENT`; пиннинг и запрет `sched_setaffinity` как в `denyIfPinned` |
| `NoCoredump` | `true` |
| `Name` | `sandbox-<id[:12]>` |

`<data>` целиком, `sandbox.db` и чужие `sandboxes/<id>` в гранты не входят и поэтому недоступны.

### 5.3 Корень песочницы и алиас `/home/user`

Реальный home песочницы — `<data>/sandboxes/<id>/home`. Контракт API при этом обещает `HOME=/home/user`, venv в `/home/user/venv`, npm-префикс `/home/user/.npm-global`, рабочую папку `/home/user/workspace`. Подход тот же, что в air-claw: реальный корень у каждого свой, известные алиасы переводит бэкенд (там — `rewriteSessionUploadAlias` и `resolvePath` в `internal/tools/filesystem.go`).

Перевод делает демон, реальный home он получает через `SANDBOX_DAEMON_HOME`:

| Где | Что переводится |
| --- | --- |
| Файловый API: `path`, `src`, `dest` | Префикс `/home/user` → реальный home. Ответы обратного перевода не требуют: `list` отдаёт относительные пути, `stat` — путь из запроса. |
| Exec: `workdir` | Префикс `/home/user` → реальный home. Пустой `workdir` → реальный home. |
| Exec: значения `env` | Префикс и вхождения `/home/user` как отдельного пути. |
| Exec: текст команды | Вхождения `/home/user`, за которыми идёт `/`, пробел, кавычка, `:` или конец строки. Включено по умолчанию, выключается `SANDBOX_DAEMON_REWRITE_COMMAND_HOME=false`. |
| Окружение команды | `HOME` и `PATH` строятся от реального home. |

Чего перевод не покрывает (описать в `docs/API.md`):

- вывод команд не переписывается: `pwd`, `echo $HOME`, трассировки показывают реальный путь;
- `/home/user`, собранный внутри программы (в скрипте, в файле конфигурации), не переводится: надо использовать `$HOME` или `~`;
- путь вне своего home и системных каталогов даёт `EACCES`, а не «файл не найден».

Перевод — это удобство, а не граница безопасности: границу держит Landlock, и ошибочный перевод не открывает чужой каталог.

Шаблон home собирается в образе в `/opt/sandbox/template` шагами из `Dockerfile.sandbox` (venv из `sandbox-venv/requirements.txt`, `npm ci` в `sandbox-workspace/`). Заполнение при создании песочницы:

1. `cp -a --reflink=auto` шаблона в `home`;
2. переписать shebang в `venv/bin/*` на реальный путь (или пересоздать скрипты через `python -m venv --upgrade`);
3. записать `.npmrc` с `prefix=<home>/.npm-global`.

Пул заранее заполненных каталогов — оптимизация на потом, если create окажется медленным.

### 5.4 Демон

- `cmd/daemon`: `--listen-addr` принимает `unix:<path>`. TCP-режим остаётся для тестов.
- `internal/daemon/exec.go`, `user.go`: `HOME` и `PATH` из окружения демона вместо констант. `PrepareSandboxUser` и `commandSysProcAttr` для не-root уже ничего не делают.
- Новый файл с переводом путей (раздел 5.3) и тестами, включая попытки выхода через `..` и симлинки.
- Удаляются `volume_mount.go`, `volumebuild/`, `volumedrives/` и режим сборки тома в `cmd/daemon/main.go`.
- Демон остаётся отдельным бинарём без cgo (`/usr/local/bin/sandbox-daemon`), чтобы в песочнице не грузилась `libsandlock_ffi.so`.

### 5.5 Один процесс

Новый `cmd/sandbox-service` заменяет `cmd/api`, `cmd/runner-docker`, `cmd/runner-firecracker.ee`.

Шаг 1 (минимальный diff, поведение API не меняется):

- `runtime.Runtime` создаётся в том же процессе;
- вызовы `runnerctl.CreateSandbox/StopSandbox/DeleteSandbox` заменяются интерфейсом с локальной реализацией поверх логики `SandboxControlGRPC` (проверка опций, маппинг ошибок в отказ по ёмкости);
- HTTP-прокси API → раннер идёт через in-memory listener: `runner.NewRouter` обслуживается `http.Server` на pipe-соединениях, транспорт API их набирает. Стриминг exec, ранние ответы и лимиты раннера работают как раньше;
- реестр раннеров — один статический локальный раннер;
- убираются: gRPC-серверы и клиенты, `internal/grpctls`, `internal/runner/register`, `middleware_auth` раннера, все `*_GRPC_*`, `*_TLS_*`, `*_REGISTRATION_TOKEN`, `SANDBOX_RUNNER_API_KEYS`, `SANDBOX_API_RUNNER_API_KEY`.

Шаг 2 (упрощение API): убрать Postgres, тома, scaler, cordon, placement-ретраи, `proto/` и сгенерированный `pb`.

### 5.6 Образ и compose

Один `Dockerfile`:

- builder: `golang:1.27-bookworm`; скачивает sandlock (R5) с проверкой SHA256 в `/usr/local`; `CGO_ENABLED=1 go build -tags sandlock ./cmd/sandbox-service`; `CGO_ENABLED=0 go build ./cmd/daemon`;
- runtime: `debian:bookworm-slim` + пакеты и Node из `Dockerfile.sandbox` (без `e2fsprogs`), `libsandlock_ffi.so`, оба бинаря, шаблон home; снятие setuid-битов; `USER 1000:1000`.

Один `compose.yaml`:

```yaml
services:
  sandbox-service:
    build: .
    ports: ["8080:8080"]
    environment:
      SANDBOX_API_KEYS: ${SANDBOX_API_KEYS:?set an API key}
    volumes: ["sandbox-data:/var/lib/sandbox"]
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    mem_limit: 8g
    pids_limit: 4096
    stop_grace_period: 60s
volumes:
  sandbox-data:
```

Без `privileged`, без `runtime: sysbox-runc`, без docker.sock. Нужен ли нестандартный seccomp-профиль Docker, выясняет спайк.

При непройденном probe сервис не стартует и пишет причину; запуска без изоляции нет.

### 5.7 Конфигурация

Остаются: `SANDBOX_API_KEYS`, `SANDBOX_API_LISTEN_ADDR`, `SANDBOX_API_DATA_DIR`, `SANDBOX_API_IDLE_*`, `SANDBOX_API_MAX_*`, `SANDBOX_API_DEFAULT_MAX_SANDBOXES`, `SANDBOX_API_ENABLE_CORS`, `SANDBOX_API_METRICS_*`, `SANDBOX_RUNNER_DEFAULT_{MEMORY_MB,CPU_PERCENT,PIDS_MAX}`, `SANDBOX_RUNNER_CAPACITY_TOTAL`, `SANDBOX_RUNNER_MAX_{EXEC_TIMEOUT,INFLIGHT_PER_SANDBOX,FILE_BYTES}`, `SANDBOX_EXEC_*`.

Новые: `SANDBOX_SANDLOCK_TEMPLATE_DIR`, `SANDBOX_SANDLOCK_NET_DENY_PRIVATE`, `SANDBOX_SANDLOCK_NET_DENY_LOOPBACK`, `SANDBOX_SANDLOCK_NET_DENY_EXEMPT`, `SANDBOX_SANDLOCK_NET_ALLOW_BIND`, `SANDBOX_DAEMON_HOME`, `SANDBOX_DAEMON_REWRITE_COMMAND_HOME`.

Удаляются: всё `*_DOCKER_*`, `*_GRPC_*`, `*_TLS_*`, `*_POSTGRES_*`, `*_VOLUME_*`, `*_SCALER_*`, `*_REGISTRATION_*`, `SANDBOX_RUNNER_ID`, `SANDBOX_RUNNER_HTTP_BASE_URL`, `SANDBOX_RUNNER_ENABLE_CGROUPS`, `SANDBOX_RUNNER_*DISK_QUOTA*`.

## 6. Совместимость API

| Возможность | В `feat/sandlock` |
| --- | --- |
| Песочницы: create/get/list/delete, ephemeral, idempotent create | Без изменений |
| Exec: стрим, resume, delete, таймауты | Без изменений, кроме путей в выводе (раздел 5.3) |
| Файлы: read/write/append/archive/copy/move/delete/mkdir/list/stat | Без изменений; пути `/home/user/...` переводятся |
| `egress: public / none` | Без изменений по смыслу; реализуется правилами sandlock |
| Idle stop, wake, idle delete, `409 sandbox_restarted` | Без изменений |
| Tenants, ключи, квоты, provisioner-ключи | Без изменений |
| Лимит памяти, процессов, CPU | Есть. Память — анонимная rw-память дерева процессов, не cgroup |
| Дисковая квота | Нет. Ограничение — размер volume |
| Тома (`volumes` в create, shared volumes) | Нет. Необязательный том принимается и возвращается с `attached: false`; обязательный — `400` |
| Code-песочницы (`/code/sandboxes`) | Работают на sandlock с рантаймом `n8n-js`; `n8n-python` — `502` |
| `/admin/runners`, cordon, `/admin/scaler` | Удаляются на шаге 2 |
| root, `apt-get` в песочнице | Нет, как и сейчас |
| SDK | Не меняется |

## 7. Что удаляем из репозитория

Этап 1 (листья, код API не затрагивается):

- **CI/CD:** `.github/` целиком (21 workflow, 3 composite action, скрипты, `CODEOWNERS`, шаблон PR), `renovate.json`, `scripts/set-release-version.sh`, `docs/RELEASE.md`.
- **Firecracker:** `internal/runner/runtime/firecracker.ee/`, `cmd/runner-firecracker.ee/`, `scripts/firecracker.ee/`, `scripts/firecracker-golden-build/`, `scripts/package-firecracker-golden-build.sh`, `scripts/test-firecracker-golden-build-bundle.sh`, `Dockerfile.ee.runner-firecracker`, `BUNDLE.md`, `LICENSE_EE.md`, `docs/quickstart-firecracker-linux.md`, `e2e/run-firecracker*.sh`, `e2e/lib/restart-firecracker-runner.sh`.
- **Docker/Sysbox:** `internal/runner/runtime/docker/`, `cmd/runner-docker/`, `Dockerfile.runner-dind`, `scripts/start-runner.sh`, `scripts/setup-sysbox.sh`, `compose.linux.yaml`, `compose.macos.yaml`, `compose.tls.yaml`, `scripts/bootstrap-mtls.sh`, `scripts/docker-compose-local.sh`, `scripts/run-locally.sh`. `Dockerfile.api` и `Dockerfile.sandbox` удаляются после переноса их шагов в новый `Dockerfile`.
- **Kubernetes:** `charts/`, `docs/quickstart-k8s.md`, `docs/cert-manager-k8s.md`.
- **macOS:** `docs/quickstart-macos.md`, `docs/examples/compose.macos.yaml`, `internal/codedaemon/worker_darwin.go`.
- **e2e-инфраструктура:** `e2e/infra/` (Terraform, Azure), `e2e/run-two-runners.sh`, `e2e/run-postgres*.sh`, `e2e/run-no-runner.sh`, `e2e/run-all.sh`, `cmd/e2e-runnerctl/`, `e2e/code-runtime/`.
- **e2e-спеки:** все с тегами `FIRECRACKER_ONLY` и `DOCKER_ONLY`; `placement-*`, `runner-cordon`, `admin-runners`, `multi-pod-api`, `disk-quota`, `code-sandbox`, `sandbox-volumes`, `volume-*`, `sandbox-clock`.
- **Прочее:** `benchmarks/`, `docs/grpcurl-debug.md`, `scripts/smoke-dev-sandbox.sh`.

Этап 2 (вместе с упрощением API): `internal/api/store/*postgres*`, `internal/api/registry/postgres.go`, `internal/api/volumes/`, `internal/api/volumestore/`, `internal/volume/`, `internal/runner/volumecache/`, `internal/runner/grpc_volume_build.go`, `handlers_volume_*`, `handlers_scaler.go`, `handlers_runners.go`, `internal/runner/cordon/`, `proto/`, `internal/api/grpc/`, `docs/volume-store-helper.md`, цель `test-integration`, зависимости `pgx`, `grpc`, `protobuf`.

Остаётся и адаптируется: `sdk/`, `playground/`, `sandbox-venv/`, `sandbox-workspace/`, `scripts/smoke-sandbox.sh`, `scripts/smoke-local-sandbox.sh`, нейтральные e2e-спеки, `.golangci.yml` (правила ссылаются на удаляемые пути), `Makefile`, `AGENTS.md` (убрать Helm, Firecracker, `.ee`; добавить сборку с тегом `sandlock`).

`LICENSE.md` (Sustainable Use License) остаётся; условия форка проверить отдельно. `sandlock.zip` в репозиторий не коммитить.

## 8. Этапы

| № | Этап | Результат |
| --- | --- | --- |
| 0 | Спайк на Linux-хосте | Ответы на вопросы раздела 10 |
| 1 | Удаление листьев, переименование модуля (R4) | Репозиторий собирается, `make fmt-check vet lint test` зелёные |
| 2 | `internal/sandlock` | Пакет с тегом и заглушкой, юнит-тесты политики без cgo |
| 3 | Демон: unix-сокет, `HOME` из окружения, перевод путей | Юнит-тесты демона |
| 4 | `runtime/sandlock` + шаблон home | Тесты с тегом: create, exec, stop, wake, crash, delete, изоляция двух песочниц |
| 5 | `cmd/sandbox-service`, шаг 1 раздела 5.5 | Один бинарь, без gRPC и mTLS |
| 6 | `Dockerfile`, `compose.yaml` | `docker compose up`, проходит smoke |
| 7 | Упрощение API, шаг 2 раздела 5.5 | Удалены Postgres, тома, scaler, cordon, proto |
| 8 | e2e и документация | Один сценарий e2e против compose; `docs/` описывает только то, что есть |

Переименование модуля — отдельный коммит без других правок: так upstream-патчи проще переносить заменой пути импорта.

e2e: `e2e/run.sh`, `e2e/lib/common.sh` и `e2e/tests/helpers.ts` сейчас запускают API и раннер через `docker run` и ходят в `docker` CLI; их надо переписать под один `docker compose up`.

`Makefile`: цели `build`, `test`, `test-sandlock` (с тегом, пропускается без Landlock), `docker`, `up`, `down`, `smoke`; SDK- и shell-цели остаются.

Документация: переписать `README.md`, `docs/README.md`, `docs/architecture.md`, `docs/security-model.md`, `docs/configuration.md`, `docs/limits.md`, `docs/development.md`, `docs/observability.md`, `docs/quickstart-linux.md`, `docs/examples/compose.linux.yaml`; в `docs/API.md` убрать тома, code, scaler, runners и добавить раздел про пути и лимиты; в `sdk/README.md` — примечание про пути.

## 9. Модель безопасности

Чем это отличается от контейнера и microVM:

- Нет mount, PID, network и user namespaces. Все песочницы и сам сервис работают под одним uid и в одной сети. Границу держат Landlock (ФС, сигналы, abstract unix-сокеты) и seccomp-супервизор (сеть, `/proc`, лимиты).
- Ядро хоста общее, без дополнительного слоя namespaces. Уязвимость ядра или sandlock — выход на контейнер сервиса со всеми песочницами.
- Супервизор — поток внутри процесса сервиса. Его ошибка затрагивает сервис.
- Лимит памяти считается на песочницу, суммарного лимита нет: сумму ограничивают `mem_limit` контейнера и `CAPACITY_TOTAL`.
- Дисковой квоты нет: одна песочница может заполнить volume.

Обязательные автоматические проверки (этапы 4 и 8):

1. Песочница A не читает, не листает и не пишет home песочницы B, `sandbox.db`, `<data>`.
2. A не подключается к `daemon.sock` песочницы B и не посылает сигналы процессам B и сервиса.
3. `egress=none`: нет TCP, UDP, DNS. `egress=public`: недоступны loopback (порт API сервиса), private-диапазоны, `169.254.169.254`; DNS работает.
4. Окружение сервиса (`SANDBOX_API_KEYS`) не видно ни в `env`, ни в `/proc`.
5. Превышение памяти и числа процессов убивает песочницу, а не сервис; fork-бомба не роняет контейнер.
6. После stop и delete не остаётся процессов.
7. Симлинк из home наружу и путь с `..` не дают доступа через файловый API демона.

`docs/security-model.md` должен прямо сказать: это изоляция для доверенной команды и полудоверенного кода, а не для враждебного multi-tenant.

## 10. Вопросы для спайка (этап 0)

1. Работает ли `Sandbox.Popen` долгоживущего процесса в контейнере с `cap_drop: ALL`, `no-new-privileges`, uid 1000 и стандартным seccomp-профилем Docker. Нужен ли `DisableRegistration` (в air-claw создание контрольного сокета в одной из сред было запрещено).
2. Может ли процесс в песочнице сделать `bind()` unix-сокета в своём `run/`, а сервис снаружи — `connect()` к нему.
3. Убивает ли `Kill()` всё дерево, включая процессы в своих группах (`Setpgid` в `HandleExec`). Что происходит с детьми при падении сервиса.
4. Считаются ли `MaxMemory` и `MaxProcesses` на всё дерево, и как ведёт себя Node (большой резерв виртуальной памяти) под `MaxMemory`.
5. Накладные расходы seccomp-notify на `npm install` и `tsc`.
6. Сколько длится заполнение home (`cp -a` шаблона с `node_modules`) на целевой ФС.
7. Работает ли venv после копирования и правки shebang; работает ли `npm install -g` с префиксом в реальном home.

## 11. Открытые решения

- **D1 (решено: перенесены на sandlock, раздел 12).** Code-песочницы: вернуть на sandlock позже или удалить `internal/codedaemon`, `internal/codetask`, `cmd/code-daemon`, `handlers_code*`. В upstream нет публикуемого образа рантайма, только e2e-заглушка. Предложение: удалить на этапе 7.
- **D2 (решено: удалены, вместо них `/shared`).** Тома: вернуть позже как read-only каталоги (`FSReadable`) или удалить из API насовсем. Предложение: удалить на этапе 7.
- **D3.** Tenants и provisioner-ключи: оставить как есть (предложение) или упростить до одного набора admin-ключей.

## 12. Состояние работ

Сделано в рабочем дереве `feat/sandlock`:

| Этап | Что сделано | Как проверено |
| --- | --- | --- |
| 1 | Удалены `.github/`, Helm, Firecracker, docker-рантайм, DinD-образы, mTLS-скрипты, Terraform, специфичные e2e-спеки. Модуль переименован. | `GOOS=linux go vet ./...` |
| 2 | `internal/sandlock`: политика сети, системные пути, ресурсы, запуск под тегом, заглушка без тега. | Юнит-тесты (без тега) |
| 3 | Демон: `--listen-addr unix:<path>`, `SANDBOX_DAEMON_HOME`, перевод `/home/user`, `TMPDIR` для команд. | Только компиляция под Linux: тесты `internal/daemon` на Windows не собираются |
| 4 | `internal/runner/runtime/sandlock`: жизненный цикл, шаблон home, подхват после рестарта. | Юнит-тесты на фейковом процессе |
| 5 | `cmd/sandbox-service`: API и раннер в одном процессе через `internal/inprocess`; `runnerctl.UseLocal`; `LoadLocalAPI`, `LoadLocal`. | Компиляция под Linux, тесты `internal/inprocess` и конфигурации |
| 6 | `Dockerfile`, `compose.yaml`, `Makefile`, `.golangci.yml`, `AGENTS.md`. | Образ не собирался: на машине нет Docker |
| 8 | `README.md`, `docs/README.md`, `docs/quickstart-linux.md`, `docs/sandlock.md`, раздел про пути в `docs/API.md`. | — |

Линтер (`golangci-lint` v2.15.0, `GOOS=linux`) на изменённом коде чистый. Файл `internal/sandlock/start_enabled.go` (cgo, тег `sandlock`) не компилировался ни разу.

### Результаты первой проверки на Linux (2026-12-04)

Хост: LXC-контейнер на Proxmox, Ubuntu 22.04, ядро 6.17.4, Landlock ABI 7, Docker 29.10.1; интернет только через прокси на приватном адресе.

| Что | Результат |
| --- | --- |
| `go test -race ./...` | Зелёный, 30 пакетов. Исправлены два моих теста (ошибки в тестах) |
| Сборка образа | Проходит, 968 МБ. `start_enabled.go` скомпилировался без правок. В `Dockerfile` добавлены повторы скачивания: прокси рвёт часть соединений |
| Старт под стандартным seccomp-профилем Docker | **Не работает**: `sandlock: popen failed`, сервис отказывается стартовать. С `seccomp=unconfined` работает; добавлено в `compose.yaml` (в air-claw так же). AppArmor менять не нужно |
| Создание песочницы | 1,4–2,0 с вместе с копированием шаблона |
| Перевод `/home/user` | Работает в командах, `workdir` и файловом API |
| `pip install`, `npm install -g`, venv после копирования | Работают |
| Лимит памяти 512 МБ | **Слишком мал**: sandlock считает зарезервированную память, `node -e` убивается. С 1024 МБ работает; значение по умолчанию поднято до 2048 |
| Сеть | Работает. В сети с прокси на приватном адресе нужны `SANDBOX_SANDLOCK_NET_DENY_EXEMPT=<прокси>` и переменные прокси в `env` запроса |
| `/shared` | Читается, запись запрещена |

Изоляция (таблица 6 гайда) — все пункты пройдены:

- чужой home, `api.db`, data-dir: отказ; в `/proc` видны только свои процессы, окружения сервиса нет; сигнал процессу 1: отказ;
- сокет чужого демона напрямую и через свой симлинк: `Permission denied`;
- подмена своего сокета симлинком на чужой: новые соединения сервис отклоняет (`foreign listener`, клиенту `503`), в чужой песочнице ничего не выполнилось;
- loopback (`127.0.0.1`, `::1`, `::ffff:127.0.0.1`, `0.0.0.0`), адрес контейнера (в том числе `::ffff:`), metadata: отказ сразу;
- UDP на loopback и приватные адреса: отказ; `egress=none`: нет ни сети, ни DNS;
- превышение памяти: процесс убит; fork-бомба: `Cannot fork`, сервис жив;
- симлинк на `/etc/shadow` и `api.db` через файловый API: отказ; песочница с `chmod 000`: удаляется.

Жизненный цикл (таблица 7):

- после delete не остаётся процессов, включая запущенные через `nohup` и `setsid` — главный открытый риск снят;
- PID слушателя сокета совпадает с PID от sandlock, проверка `SO_PEERCRED` работает;
- убитый демон: следующий запрос получает `409 sandbox_restarted`, затем песочница работает, файлы на месте;
- `docker compose restart` и `kill -9` сервиса: процессов песочниц не остаётся, песочница будится запросом, файлы на месте.

Найденные мелочи, не исправлены:

- файловый API отвечал `500` на отказ в доступе; исправлено, теперь `403`;
- внутри песочницы не резолвится собственное имя хоста (`hostname -i`);
- в образе нет `ps` (как и в upstream).

### Очистка и повторная проверка (2026-12-04)

Удалено около 29 000 строк; в `internal` и `cmd` осталось около 31 500 строк Go. Коммиты:

| Блок | Коммит | Удалено строк |
| --- | --- | --- |
| 1. Тома | `0dd6609` | 18 344 |
| 3. Postgres | `d1996d9` | 1 804 |
| 4. gRPC, mTLS, protobuf | `d16bca7` | 6 782 |
| 5. Реестр раннеров, placement, cordon, scaler | `5228a4d` | 2 055 |
| 6. Остатки раннера как сервиса | `bb0c0bb` | 515 |

Что изменилось для клиента API:

- `/shared-volumes`, `/admin/runners`, cordon, `/admin/scaler` отвечают `404`; ключи ролей scaler и volume-publisher получают `401`;
- поле `volumes` в create: необязательные тома принимаются и возвращаются с `attached: false`, `reason: not_found` (как в upstream для ненайденного тома); обязательный том — `400`. В ответах `GET` поля `volumes` нет;
- текст ошибки create без префикса `rpc error`; ответ `502 runner did not apply the requested egress` больше не возникает;
- метрики раннера отдаются на общем `/metrics`; метрики томов, placement, cordon и сертификатов удалены.

Остальные маршруты, поля и коды ответов не менялись.

SQLite: старые базы открываются. Колонки `volumes` и `runner_*` больше не читаются и не пишутся; таблица `shared_volumes` удаляется при старте.

Повторная проверка на собранном после очистки образе:

| Проверка | Результат |
| --- | --- |
| `go test -race ./...` на Linux | 20 пакетов, без падений |
| `go vet`, `golangci-lint` v2.15.0 | чисто |
| Сборка образа, старт, probe | проходит, 955 МБ |
| Сеть, `pip install`, `npm install -g` | работают |
| Изоляция (таблица 6 гайда, 17 пунктов) | все пройдены, результаты те же |
| Жизненный цикл (таблица 7) | процессов после delete нет; падение демона → `409`; `kill -9` сервиса → файлы на месте |
| API (`scripts/api-check.py`) | 63 проверки из 63 |

`scripts/api-check.py` проходит по клиентским маршрутам: песочницы (в том числе свой `id`, `egress`, `ephemeral`, повторный create), exec (события, `env`, `workdir`, таймаут, resume, отмена), все файловые операции, tenants, ключи, квоты, изоляция между tenants, удалённые маршруты.

На 2026-12-04 не были проверены SDK против живого сервиса, e2e и n8n. SDK и e2e проверены 2026-12-08 (ниже); с живым n8n сервис не проверялся.

Оставлено осознанно, хотя в списке очистки было:

- `reapSandboxIfRunnerGone`: рантайм всё ещё может ответить «песочница не найдена», и без этой функции в базе осталась бы битая запись;
- строки ошибок со старыми словами («failed to create container», «guest crash»): клиенты могут сверяться с текстом;
- неиспользуемые поля записи `ContainerIP`, `DaemonPort`, `RootfsPath`, `SocketPath` и комментарии про «API pod» в `internal/api`.

### Порядок работ на Linux

Все шаги выполнены.

| № | Работа | Что даст |
| --- | --- | --- |
| 1 | `make vet`, `make all`, `make test` | Первый прогон пакетов `internal/api`, `internal/runner`, `internal/daemon`, которые на Windows не собираются |
| 2 | Установка `libsandlock_ffi.so`, `make test-sandlock` | Первая компиляция `start_enabled.go`; тесты с настоящей песочницей пишутся здесь |
| 3 | Запуск сервиса напрямую или `docker compose up` | Проверка `Dockerfile` и старта |
| 4 | Базовый сценарий (таблица 5) | Ответы на вопросы 5–7 спайка |
| 5 | Проверки изоляции и жизненного цикла (таблицы 6 и 7) | Ответы на открытые вопросы ниже |
| 6 | Автотесты с тегом, e2e, `scripts/smoke-sandbox.sh` | Этап 8 |
| 7 | Упрощение API | Этап 7 |

Если в Linux-окружении нет Docker (контейнер без вложенного Docker), сервис запускается напрямую, а сборка образа проверяется отдельно на хосте с Docker.

Проверка безопасности (независимый проход по диффу) нашла и уже исправлено:

- подмена `run/daemon.sock` симлинком на сокет чужой песочницы: сервис принимает соединение, только если слушает запущенный им процесс (`SO_PEERCRED`), а демон обслуживает соединение только после своего токена (`SANDBOX_DAEMON_TOKEN`, новый на каждый старт);
- песочница могла сделать себя неудаляемой через `chmod 000`: удаление возвращает права каталогам и повторяет;
- при старте каталог песочницы стирался при любой ошибке чтения `meta.json` и при пустой базе: теперь стирается только незавершённый create, `meta.json` пишется с `fsync`, при пустой базе ничего не удаляется;
- deny-правила сети дублируются для UDP; порты самого сервиса запрещены на всех адресах контейнера независимо от переключателей;
- `SANDBOX_SANDLOCK_READABLE_PATHS` и data-dir проверяются на пересечение и на допустимые символы;
- `Wait` больше не может зависнуть навсегда на незакрытом пайпе; убраны `/dev/tty` и `/dev/ptmx`; cordon работает с ID `local`.

Открытые вопросы той же проверки, решаются только тестом на Linux:

1. **Убивает ли stop/delete все процессы.** Go-обёртка шлёт `SIGKILL` одной группе процессов, а демон запускает каждую команду в своей группе (`Setpgid`). Если нативная часть sandlock не добивает остальные группы, фоновые процессы переживают stop и delete. Это первый тест спайка; запасной план — запретить `setpgid`/`setsid` в песочнице или убивать дерево самим.
2. PID слушателя сокета совпадает с `Process.Pid()`. Если sandlock запускает команду через промежуточный процесс, проверку `SO_PEERCRED` надо ослабить до «потомок корневого процесса».
3. Действуют ли deny-правила на UDP и на адреса вида `::ffff:127.0.0.1`.
4. Может ли песочница подключиться к сокету чужого демона через свой симлинк (токен это закрывает, но проверить стоит).
5. Что видно в `/proc`: `environ` и `cmdline` сервиса и чужих песочниц.
6. Сумма лимитов песочниц против лимитов контейнера: 16 песочниц по 256 процессов упираются в `pids_limit: 4096`. Значения в `compose.yaml` надо подобрать под `CAPACITY_TOTAL`.

Все шесть вопросов закрыты тестами: 1–5 — автотестами с тегом `sandlock` и e2e, 6 — описанием в `docs/sandlock.md` (значения задаются `SANDBOX_PIDS_LIMIT` и `SANDBOX_MEMORY_LIMIT`).

### Доделка (2026-12-08)

**Code-песочницы на sandlock.** `/code/sandboxes` работает. Code-песочница — sandlock-песочница с `code-daemon` (unix-сокет и токен, как у `sandbox-daemon`; общий код в `internal/daemonlisten`). Create только создаёт каталог `work`, `run`, `tmp` (0,01 с); демон и рантайм стартуют с первой задачей (0,8 с), следующие задачи — 0,01 с. Сети нет, home и `/shared` нет. Раскладка окружения взята из air-claw: рантайм и его пакеты лежат в образе (`/opt/sandbox/code-runtime`, владелец root) и выданы песочнице только на чтение.

Формат задач снимать с живого n8n не пришлось: он опубликован в репозитории n8n, пакет `@n8n/code-task-contract`, а эталонный рантайм — `@n8n/code-runtime-js` (в npm не публикуется). Наш `code-runtime/n8n-js/runtime.cjs` реализует версию 1 контракта и строит встроенные `$input`, `$json`, `$('Node')` пакетом `n8n-workflow` 3.4.3 из npm.

Ограничения:

- `n8n-python`: в контракте n8n есть только `language: 'javascript'`, формата Python-задач нет. Рантайма в образе нет, create отвечает `502`;
- память: sandlock считает зарезервированную память, `code-daemon` с Node резервируют около 700 МБ до первой задачи. К `memoryMb` прибавляется `SANDBOX_SANDLOCK_CODE_MEMORY_OVERHEAD_MB` (по умолчанию 1024);
- рантайм не умеет останавливать задачу (как и рантайм n8n): при таймауте или отмене демон через 5 с убивает рантайм, и песочницу надо пересоздать;
- задачи одной code-песочницы не изолированы друг от друга; `customData` и `staticData` из задачи не возвращаются;
- версия `n8n-workflow` зашита в образ, `runtimeVersion` из create не используется. С живым n8n не проверялось.

**Дефекты, найденные проверкой SDK и e2e, исправлены:**

- `writeFiles` SDK отвечал `500`: SDK шлёт архив с корнем `/` и именами `home/user/...`. Теперь такой архив распаковывается в реальный home, запись вне `/home/user` — `403`;
- список файлов без `path` отвечал `500`; теперь отдаёт home;
- ошибки файлового API показывали реальный путь; теперь `/home/user`;
- процесс, чей родитель завершился, уходил из дерева песочницы и не мог запускать программы (`execve` → `EFAULT`), то есть `nohup cmd &` ломался. Демон стал subreaper: забирает таких потомков и подбирает их после завершения;
- две песочницы с одинаковыми первыми 12 символами ID не могли работать одновременно (имя sandlock строилось из префикса). Имя теперь содержит ID целиком;
- файловый API отвечает `403`, а не `500`, на отказ ядра.

**Автотесты:**

| Проверка | Результат на хосте |
| --- | --- |
| `go test -race ./...` | 21 пакет, без падений |
| `make test-sandlock` (настоящие песочницы, 17 тестов: пункты 1–7 раздела 9 и жизненный цикл) | 21 пакет, без падений |
| `go vet` (с тегом и без), `golangci-lint` v2.15.0 на изменённом коде | чисто |
| `make code-runtime-test` | 21 из 21 |
| `make sdk-test` | 175 из 175 |
| `shfmt`, `shellcheck` | чисто |
| `scripts/api-check.py` | 65 из 65 |
| `scripts/code-check.py` (задачи в формате n8n, изоляция, память, таймаут) | 38 из 38 |
| SDK против живого сервиса (сценарий `sdk/README.md`, `writeFiles`, code-песочницы) | 22 из 22 |
| `make smoke` | проходит |
| e2e (`e2e/run.sh`, `docker compose`) | основная фаза: 159 прошли, 1 пропущен (на хосте нет публичного DNS); фаза простоя: 7 прошли |

e2e и smoke переписаны под один контейнер; спеки изоляции и жизненного цикла повторяют таблицы 6 и 7 гайда, `code-sandbox.spec.ts` гоняет задачи в code-песочницах.

**Безопасность.** Два независимых прохода по диффу: критических, высоких и средних находок нет. Внесены мелкие усиления: code-песочница с негодным `meta.json` не подхватывается, read-гранты сверяются и с каталогом базы, после начала остановки сервиса песочницы не стартуют, тесты рантайма не попадают в образ.

**Документация.** `docs/` описывает только текущий сервис: переписаны `configuration.md`, `limits.md`, `observability.md`, `API.md`; удалены `architecture.md`, `security-model.md`, `development.md`.

**Осталось:**

- проверка с живым n8n (переменная `N8N_CODE_TASKS_BACKEND` на стороне n8n; версию `n8n-workflow` в `code-runtime/n8n-js/package.json` подобрать под версию n8n);
- решение по Python-задачам (ждать формата от n8n или не делать);
- внутри песочницы не резолвится собственное имя хоста; в образе нет `ps`.

## 13. Критерии приёмки v1

- `docker compose up -d` на чистом Linux-хосте поднимает один контейнер; `GET /healthz` отвечает 200.
- Сценарий из `sdk/README.md` проходит без изменений в клиентском коде: create, exec, запись и чтение файла по пути `/home/user/...`, delete.
- `pip install` и `npm install -g` работают внутри песочницы.
- Проверки 1–7 раздела 9 автоматизированы и зелёные.
- Idle stop, wake и рестарт контейнера не теряют файлы песочницы.
- В репозитории нет Firecracker, Docker-рантайма, Helm, Postgres, gRPC, mTLS и `.github/`; `make fmt-check vet lint test` и `make sdk-test` зелёные.
