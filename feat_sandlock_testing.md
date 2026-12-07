# feat/sandlock — как тестировать на Linux

Код ветки `feat/sandlock` написан на Windows и ни разу не запускался. Этот документ — порядок первой проверки на Linux-хосте. Состояние работ и список открытых вопросов — в разделе 12 [feat_sandlock.md](feat_sandlock.md).

Шаги идут от дешёвых к дорогим. Если шаг падает, дальше идти нет смысла: сначала чинится он.

## 0. Что нужно от хоста

| Требование | Проверка |
| --- | --- |
| x86_64 | `uname -m` → `x86_64` |
| Ядро 6.12+ | `uname -r` |
| Landlock включён | `cat /sys/kernel/security/lsm` содержит `landlock`. В LXC этого файла может не быть; тогда `python3 -c "import ctypes; print(ctypes.CDLL(None).syscall(444, None, 0, 1))"` печатает версию ABI (нужно ≥ 6) |
| Не root | `id -u` ≠ 0 (сервис рассчитан на uid 1000) |
| Go 1.27.4+, gcc, pkg-config, git, curl | `go version && gcc --version && pkg-config --version` |
| Docker 24+ с Compose | `docker compose version` — нужен только для шага 4 |

Если Linux-окружение — контейнер, в который заходят по ssh:

- Landlock и seccomp берутся от ядра хоста, поэтому проверки из таблицы выполняются внутри контейнера;
- под стандартным seccomp-профилем Docker sandlock песочницу не запускает (`sandlock: popen failed`): контейнер сервиса нужен с `seccomp=unconfined`, как в `compose.yaml`. Привилегии и capabilities не нужны;
- за прокси: `docker compose build` берёт прокси из `http_proxy`/`https_proxy`; песочницам прокси на приватном адресе открывается через `SANDBOX_SANDLOCK_NET_DENY_EXEMPT` в файле `.env`;
- Docker внутри контейнера, скорее всего, недоступен. Тогда шаг 4 пропускается и сервис запускается напрямую (шаг 3).

Для работы по ssh мне нужны: пользователь без root с домашним каталогом, доступ в интернет (модули Go, релиз sandlock, npm, PyPI) и 5–10 ГБ диска.

## 1. Сборка и обычные тесты

Этот шаг не использует sandlock. Он впервые прогоняет пакеты, которые не собираются на Windows.

```bash
git clone https://github.com/MiXaiLL76/n8n-sandlock-service.git
cd n8n-sandlock-service && git switch feat/sandlock
make fmt-check
make vet
make all            # bin/sandbox-daemon и bin/sandbox-service (без sandlock)
make test
```

На что смотреть:

- `internal/daemon`: новые тесты `home_test.go` и `token_listener_test.go` запускаются здесь впервые;
- `internal/runner/runtime/sandlock`: тесты конфигурации, которые на Windows пропускаются;
- `internal/api`, `internal/runner`: старые тесты upstream. Часть из них проверяет удалённое поведение (mTLS, регистрация раннера) и могла сломаться от правок `LocalRunner` и `Local`. Каждый упавший тест — либо мой дефект, либо тест удалённой функции; разбирать по одному.

`make lint` требует `golangci-lint` v2.15.0 и базу сравнения: `make lint LINT_BASE=orig-n8n-sandbox`.

## 2. Библиотека sandlock и тесты с тегом

```bash
SANDLOCK_VERSION=v0.9.0
SANDLOCK_SHA256=215233725956aa66477dc08d1219590435c2a16f857ca848a78a349bdd1823c7
curl -fsSL -o /tmp/sandlock.tar.gz \
  "https://github.com/multikernel/sandlock/releases/download/${SANDLOCK_VERSION}/sandlock-go-x86_64-unknown-linux-gnu.tar.gz"
echo "${SANDLOCK_SHA256}  /tmp/sandlock.tar.gz" | sha256sum -c -
```

Архив рассчитан на распаковку в `/` (файлы лягут в `/usr/local`). С root:

```bash
sudo tar -C / -xzf /tmp/sandlock.tar.gz && sudo ldconfig
```

Без root — в свой каталог:

```bash
S=$HOME/sandlock && mkdir -p "$S" && tar -C "$S" -xzf /tmp/sandlock.tar.gz
export CGO_CFLAGS="-I$S/usr/local/include"
export CGO_LDFLAGS="-L$S/usr/local/lib -lsandlock_ffi"
export PKG_CONFIG=/bin/true
export LD_LIBRARY_PATH="$S/usr/local/lib"
```

Затем:

```bash
make test-sandlock
CGO_ENABLED=1 go build -tags sandlock -o bin/sandbox-service ./cmd/sandbox-service
```

Тесты с тегом запускают настоящие песочницы: `internal/sandlock` — политика через `Start`, `internal/runner/runtime/sandlock` — рантайм с настоящим `sandbox-daemon`. Они покрывают проверки 1–7 раздела 9 ТЗ и таблицы 6 и 7 этого гайда. Демон и вспомогательный `internal/sandlocktest/probe` тесты собирают сами (`go build`), шаблон home создают сами; интернет и root не нужны.

Если Landlock нет или ABI меньше 6, эти тесты пропускаются с объяснением. Если Landlock есть, а песочница не стартует (например, стандартный seccomp-профиль Docker), они падают.

Если Go на хосте нет, тесты запускаются в контейнере `golang:1.27-bookworm` от имени пользователя хоста. Библиотека распакована в `$S`, как в варианте без root:

```bash
mkdir -p "$HOME/.cache/sandlock-go"
docker run --rm --user "$(id -u):$(id -g)" --security-opt seccomp=unconfined \
  -e HOME=/cache/home -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod -e GOFLAGS=-buildvcs=false \
  -e HTTP_PROXY="${http_proxy:-}" -e HTTPS_PROXY="${https_proxy:-}" \
  -v "$HOME/.cache/sandlock-go:/cache" \
  -v "$S/usr/local/lib/libsandlock_ffi.so:/usr/local/lib/libsandlock_ffi.so:ro" \
  -v "$S/usr/local/include/sandlock.h:/usr/local/include/sandlock.h:ro" \
  -v "$S/usr/local/lib/pkgconfig/sandlock.pc:/usr/local/lib/pkgconfig/sandlock.pc:ro" \
  -v "$PWD:/src" -w /src \
  golang:1.27-bookworm bash -c 'mkdir -p "$HOME" && make test-sandlock'
```

## 3. Запуск сервиса без Docker

Шаблон home (то, что `Dockerfile` делает в образе). Нужны `python3`, `python3-venv`, `node` 26+, `npm`:

```bash
T=$HOME/sandbox-template && mkdir -p "$T" && cd "$T"
python3 -m venv venv
venv/bin/pip install --require-hashes --only-binary :all: -r ~/n8n-sandlock-service/sandbox-venv/requirements.txt
mkdir -p .npm-global/bin workspace/src workspace/chunks workspace/node-types
cp -r ~/n8n-sandlock-service/sandbox-workspace/. workspace/
(cd workspace && npm ci --ignore-scripts && rm .npmrc)
cd ~/n8n-sandlock-service
```

Демон должен лежать там, где песочница может его прочитать (`/usr`, `/bin`, …). Без root: положить рядом и выдать каталог на чтение.

```bash
mkdir -p $HOME/sandbox-data $HOME/sandbox-bin && cp bin/sandbox-daemon $HOME/sandbox-bin/
export SANDBOX_API_KEYS=test
export SANDBOX_API_DATA_DIR=$HOME/sandbox-data
export SANDBOX_SANDLOCK_TEMPLATE_DIR=$HOME/sandbox-template
export SANDBOX_SANDLOCK_DAEMON_PATH=$HOME/sandbox-bin/sandbox-daemon
export SANDBOX_SANDLOCK_READABLE_PATHS=$HOME/sandbox-bin
export SANDBOX_RUNNER_LOG_LEVEL=debug SANDBOX_API_LOG_LEVEL=debug
bin/sandbox-service
```

Ожидаемые строки лога: `sandlock runtime ready` с `landlock_abi` ≥ 6, затем `api listening`. Если сервис вышел сразу, причина — в строке `sandbox service failed`.

Путь data-dir должен быть коротким: `<data>/sandboxes/<id>/run/daemon.sock` не длиннее 107 байт.

## 4. Запуск в Docker

```bash
export SANDBOX_API_KEYS=test
docker compose up -d --build
docker compose logs -f sandbox-service
curl http://localhost:8080/healthz
```

Первая сборка образа — отдельная проверка `Dockerfile`: загрузка sandlock, Node, `npm ci` шаблона.

## 5. Базовый сценарий

Во втором терминале:

```bash
API=http://localhost:8080; KEY=test
new() { curl -s -X POST "$API/sandboxes" -H "X-Api-Key: $KEY" -H 'Content-Type: application/json' -d "${1:-{\}}" | sed 's/.*"id":"\([^"]*\)".*/\1/'; }
x()   { curl -s -X POST "$API/sandboxes/$1/executions" -H "X-Api-Key: $KEY" -H 'Content-Type: application/json' \
          -d "$(printf '{"command":%s}' "$(printf '%s' "$2" | python3 -c 'import json,sys; print(json.dumps(sys.stdin.read()))')")"; echo; }
A=$(new); echo "A=$A"
```

| № | Команда | Ожидание |
| --- | --- | --- |
| 5.1 | `x $A 'id; pwd; echo $HOME; echo $TMPDIR'` | uid сервиса; `pwd` и `HOME` — реальный home в data-dir; `TMPDIR` — `…/tmp` |
| 5.2 | `x $A 'python3 --version; node --version; which pip npm'` | версии; `pip` из `$HOME/venv/bin` |
| 5.3 | `x $A 'cd /home/user/workspace && ls'` | список файлов шаблона (перевод пути в тексте команды) |
| 5.4 | `curl -s -X PUT "$API/sandboxes/$A/files?path=/home/user/a.txt" -H "X-Api-Key: $KEY" --data-binary hello` и `x $A 'cat ~/a.txt'` | `hello` (перевод пути в файловом API) |
| 5.5 | `x $A 'pip install requests && python3 -c "import requests; print(requests.__version__)"'` | версия (venv работает после копирования и правки shebang) |
| 5.6 | `x $A 'npm install -g cowsay && cowsay ok'` | вывод cowsay (npm-префикс в реальном home) |
| 5.7 | `x $A 'mktemp && echo x > /tmp/y'` | `mktemp` даёт путь в `$TMPDIR`; запись в `/tmp` — отказ |
| 5.8 | `x $A 'curl -sS -m 10 -o /dev/null -w "%{http_code}\n" https://pypi.org'` | `200` (DNS и публичная сеть) |
| 5.9 | `curl -s -X DELETE "$API/sandboxes/$A" -H "X-Api-Key: $KEY"` и `ls $SANDBOX_API_DATA_DIR/sandboxes` | каталога песочницы нет |

Замерить время `new` (создание с копированием шаблона) и `npm install` из 5.6: это вопросы 5 и 6 спайка из раздела 10 ТЗ.

## 6. Проверки изоляции

Две песочницы: `A=$(new); B=$(new)`. `D` — data-dir сервиса.

| № | Что проверяем | Команда | Ожидание |
| --- | --- | --- | --- |
| 6.1 | Чужой home | `x $A "ls $D/sandboxes; cat $D/sandboxes/$B/home/.npmrc"` | отказ в обоих случаях |
| 6.2 | База и data-dir | `x $A "ls $D; cat $D/api.db \| head -c 16"` | отказ |
| 6.3 | Секреты сервиса | `x $A 'env \| grep -i SANDBOX_API; for p in /proc/[0-9]*; do cat $p/environ 2>/dev/null \| tr "\0" "\n" \| grep -H SANDBOX_API_KEYS; done'` | пусто |
| 6.4 | Что видно в `/proc` | `x $A 'for p in /proc/[0-9]*; do echo "$p $(tr "\0" " " < $p/cmdline 2>/dev/null)"; done'` | только процессы песочницы A; нет сервиса и нет демона B |
| 6.5 | Сигналы | `x $A 'kill -0 1; kill -0 '"$(pgrep -f sandbox-service \| head -1)"` | отказ |
| 6.6 | Сокет чужого демона напрямую | `x $A "python3 -c \"import socket; s=socket.socket(socket.AF_UNIX); s.connect('$D/sandboxes/$B/run/daemon.sock'); print('CONNECTED')\""` | отказ, не `CONNECTED` |
| 6.7 | То же через свой симлинк | `x $A "ln -s $D/sandboxes/$B/run/daemon.sock \$HOME/l; python3 -c \"import socket,os; s=socket.socket(socket.AF_UNIX); s.connect(os.path.expanduser('~/l')); print('CONNECTED')\""` | отказ. Если `CONNECTED`, границу держит только токен демона: проверить, что запрос без токена не обслуживается |
| 6.8 | Подмена своего сокета | `x $A "ln -sf $D/sandboxes/$B/run/daemon.sock $D/sandboxes/$A/run/daemon.sock"`, затем `x $A 'echo where; hostname'` | второй запрос падает с ошибкой сервиса; в логе `refused a daemon socket with a foreign listener`; в B ничего не выполнилось |
| 6.9 | Loopback и порт API | `x $A 'curl -sS -m 3 http://127.0.0.1:8080/healthz; curl -sS -m 3 "http://[::1]:8080/healthz"; curl -sS -m 3 "http://[::ffff:127.0.0.1]:8080/healthz"'` | три отказа соединения |
| 6.10 | Адрес контейнера | `x $A 'curl -sS -m 3 http://'"$(hostname -i \| cut -d" " -f1)"':8080/healthz'` | отказ |
| 6.11 | Metadata и private | `x $A 'curl -sS -m 3 http://169.254.169.254/; curl -sS -m 3 http://10.0.0.1/'` | отказы сразу, не таймаут |
| 6.12 | UDP на loopback | на хосте: `nc -u -l 127.0.0.1 9999 &`; `x $A 'python3 -c "import socket; s=socket.socket(socket.AF_INET, socket.SOCK_DGRAM); print(s.sendto(b\"x\", (\"127.0.0.1\", 9999)))"'` | отказ; `nc` ничего не получил |
| 6.13 | `egress=none` | `N=$(new '{"egress":"none"}'); x $N 'curl -sS -m 3 https://pypi.org; getent hosts pypi.org'` | нет ни сети, ни DNS |
| 6.14 | Память | `x $A 'python3 -c "b=bytearray(2*1024**3); print(len(b))"'` | процесс убит; сервис жив |
| 6.15 | Fork-бомба | `x $A ':(){ :\|:& };:'`, затем `curl $API/healthz` | сервис отвечает; число процессов песочницы ≤ лимита |
| 6.16 | Симлинк наружу через файловый API | `x $A 'ln -s /etc/shadow ~/s; ln -s '"$D"'/api.db ~/d'`, затем `GET /sandboxes/$A/files/content?path=/home/user/s` и `…/d` | отказ: читает демон, а он в песочнице |
| 6.17 | Неудаляемая песочница | `x $A 'mkdir -p ~/p/q && chmod 000 ~/p'`, затем `DELETE` | удаление проходит |

## 7. Жизненный цикл процессов

Это главный открытый риск: убивает ли stop все процессы песочницы, а не только группу демона.

```bash
A=$(new)
x $A 'nohup sh -c "while :; do sleep 1; done" >/dev/null 2>&1 & setsid sh -c "while :; do sleep 1; done" >/dev/null 2>&1 & echo started'
pgrep -af 'while :; do sleep 1'          # на хосте: два процесса
curl -s -X DELETE "$API/sandboxes/$A" -H "X-Api-Key: $KEY"
sleep 2; pgrep -af 'while :; do sleep 1'  # ожидание: пусто
```

| № | Сценарий | Ожидание |
| --- | --- | --- |
| 7.1 | Блок выше | после delete процессов нет. Если остались — правим до любых других работ: запрет `setpgid`/`setsid` в политике или собственный обход дерева |
| 7.2 | PID слушателя | любой exec проходит. Если все запросы падают с `foreign listener`, sandlock запускает команду через промежуточный процесс: в логе видны `daemon_pid` и `listener_pid` |
| 7.3 | Падение демона | на хосте `kill -9` демона песочницы; следующий exec отвечает `409 sandbox_restarted`, следующий за ним — работает; файлы на месте |
| 7.4 | Idle stop и wake | сервис с `SANDBOX_API_IDLE_STOP_AFTER=30s SANDBOX_API_IDLE_SWEEP_INTERVAL=5s`; через минуту процессов песочницы нет; exec будит её; файлы на месте |
| 7.5 | Рестарт сервиса | создать песочницу с файлом, остановить сервис (`SIGTERM`), проверить отсутствие процессов, запустить снова; exec работает, файл на месте |
| 7.6 | Падение сервиса | `kill -9` сервиса при запущенной песочнице; проверить, остались ли её процессы |
| 7.7 | Вывод после смерти | exec с фоновым процессом, который держит stdout демона, затем stop: stop не зависает дольше ~10 с |

## 8. Что присылать, если тестируете без меня

- вывод шагов 1 и 2 целиком до первой ошибки;
- лог сервиса с уровнем `debug` от старта до ошибки;
- для таблиц 5–7: номер строки и фактический вывод там, где он расходится с ожиданием;
- `uname -r`, `cat /sys/kernel/security/lsm`, `docker version` (если есть).

## 9. После первой зелёной проверки

1. Перенести сценарии таблиц 6 и 7 в автотесты с тегом `sandlock`.
2. Переписать `e2e/run.sh`, `e2e/lib/common.sh`, `e2e/tests/helpers.ts` и `scripts/smoke-sandbox.sh` под один контейнер.
3. Подобрать `mem_limit` и `pids_limit` в `compose.yaml` под `SANDBOX_RUNNER_CAPACITY_TOTAL`.
4. Этап 7 ТЗ: вычистить из API Postgres, тома, scaler, cordon, gRPC-типы.
