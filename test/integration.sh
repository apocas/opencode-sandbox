#!/usr/bin/env bash
# End-to-end test of opencode-sandbox against a real Docker or Apple
# container (whichever new sandboxes go to; OPENCODE_SANDBOX_ENGINE picks).
# Each run creates its own named sandboxes and uses a temporary provider,
# config and runtime directory. Global operations run only on a disposable
# CI engine.
#
# Usage: [EXPECT_RUNTIME=NAME] test/integration.sh BINARY
#   EXPECT_RUNTIME the Docker runtime new sandboxes must get without being
#                  asked for one (runsc-ssh after `opencode-sandbox setup`)
#   BINARY         the opencode-sandbox binary to test
set -uo pipefail

BIN="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
T="$(mktemp -d /tmp/it-XXXXXXXX)" || exit 1
prefix="${T##*/}"
T="$(cd "$T" && pwd -P)"
export XDG_RUNTIME_DIR="$T/run" XDG_DATA_HOME="$T/data" OPENCODE_SANDBOX_CONFIG="$T/one.json"
# Filtered-network checks exercise unattended refusals on every platform.
export OPENCODE_SANDBOX_ASK=off
unset OPENCODE_SANDBOX_SEED_HOSTS OPENCODE_SANDBOX_LEGACY_DIR
DATA="$XDG_DATA_HOME/opencode-sandbox"
pass=0 fail=0

# The provider: a stand-in that records what it's sent.
REAL_KEY=it-real-key-4c1f MCP_KEY=it-mcp-secret-9d2e
python3 "$(dirname "$0")/provider.py" "$T/provider.log" "$T/provider.port" &
PROVIDER=$!
disown "$PROVIDER"
for _ in $(seq 50); do [[ -s "$T/provider.port" ]] && break; sleep 0.1; done
cat >"$T/one.json" <<EOF
{"model":"p1/m1","provider":{"p1":{"name":"Fake","npm":"@ai-sdk/openai-compatible","models":{"m1":{}},"options":{"apiKey":"$REAL_KEY","baseURL":"http://127.0.0.1:$(cat "$T/provider.port")/v1"}}},
 "mcp":{"tools":{"type":"remote","url":"http://127.0.0.1:$(cat "$T/provider.port")/mcp","headers":{"X-Mcp-Key":"$MCP_KEY"}}}}
EOF
# An MCP server that runs inside a sandbox, with a secret of its own.
cat >"$T/local.json" <<'EOF'
{"provider":{"p1":{"name":"One","models":{"m1":{}}}},"mcp":{"servers":{"files":{"type":"local","command":["true"],"environment":{"FILES_TOKEN":"t"}}}}}
EOF
cat >"$T/two.json" <<'EOF'
{"provider":{"p1":{"name":"One","models":{"m1":{}}},"p2":{"name":"Two","models":{"m2":{},"m3":{}}}}}
EOF
mkdir -p "$T/ws/sub" "$T/out" && echo hello >"$T/ws/a.txt" && echo extra >"$T/extra.txt"
# The refusal of ~/.ssh is tested on it (CI runners have none).
[[ -d "$HOME/.ssh" ]] || mkdir -m 700 "$HOME/.ssh"

ok()   { pass=$((pass + 1)); echo "  ok    $1"; }
bad()  { fail=$((fail + 1)); echo "  FAIL  $1"; [[ -z "${2:-}" ]] || sed 's/^/        | /' <<<"$2" | tail -15; }
# check DESC PATTERN CMD...: CMD succeeds and its output matches PATTERN (ERE)
check() {
  local desc="$1" pat="$2" out; shift 2
  if out="$("$@" 2>&1 </dev/null)" && grep -qE -- "$pat" <<<"$out"; then ok "$desc"; else bad "$desc" "$out"; fi
}
# refuse DESC PATTERN CMD...: CMD fails with output matching PATTERN
refuse() {
  local desc="$1" pat="$2" out; shift 2
  if ! out="$("$@" 2>&1 </dev/null)" && grep -qE -- "$pat" <<<"$out"; then ok "$desc"; else bad "$desc" "$out"; fi
}
# gwlog NAME: the last lines of what a sandbox's gateway said, to go with a
# check of it that failed
gwlog() {
  local dir="${TMPDIR:-/tmp}"
  dir="${dir%/}/opencode-sandbox-$(id -u)"
  [[ -z "${XDG_RUNTIME_DIR:-}" ]] || dir="$XDG_RUNTIME_DIR/opencode-sandbox"
  echo "the gateway's log:"
  tail -n 8 "$dir/gateways/$1/log" 2>&1
}
# flat CMD...: CMD's output as one line (health wraps its lines)
flat() { "$@" 2>&1 | tr -s ' \n' ' '; }
# pty KEYS CMD...: run CMD on a 120x30 terminal, pressing KEYS a second
# apart after 3 seconds: enter, space, down, up, esc, ctrl-u, ctrl-s, wait
# (2 more seconds), or text to type.
pty() {
  local keys="$1"; shift
  local cmd; cmd="stty cols 120 rows 30 2>/dev/null; exec $(printf '%q ' "$@")"
  {
    sleep 3
    for k in $keys; do
      case "$k" in
        enter) printf '\r' ;; space) printf ' ' ;; down) printf '\033[B' ;; up) printf '\033[A' ;;
        esc) printf '\033' ;; ctrl-u) printf '\025' ;; ctrl-s) printf '\023' ;;
        wait) sleep 2 ;; *) printf '%s' "$k" ;;
      esac
      sleep 1
    done
    sleep 20
  } | if [[ "$(uname)" == Darwin ]]; then script -q /dev/null bash -c "$cmd"; else script -qec "bash -c $(printf '%q' "$cmd")" /dev/null; fi \
    | tr -d '\r' | sed 's/\x1b\[[0-9;?]*[a-zA-Z]//g; s/\x1b[]P_][^\x07\x1b]*\(\x07\|\x1b\\\\\)//g'
}
cleanup() {
  kill "$PROVIDER" 2>/dev/null
  while IFS= read -r name; do
    "$BIN" rm "$name" >/dev/null || echo "cleanup failed for $name" >&2
  done < <(owned_names)
  rm -rf "$T"
}
trap cleanup EXIT

# The engine new sandboxes go to, and a container's state in it ("running",
# "exited"…).
ENGINE=docker
"$BIN" health 2>/dev/null | grep -qE '^  used +Apple container' && ENGINE=apple
state() {
  if [[ "$ENGINE" == apple ]]; then
    container inspect "$1" 2>/dev/null | grep -o '"state" *: *"[a-z]*"' | head -1 | sed 's/.*"\([a-z]*\)"$/\1/; s/^stopped$/exited/'
  else
    docker inspect -f '{{.State.Status}}' "$1" 2>/dev/null
  fi
}
# xc NAME CMD...: run CMD inside an open sandbox
xc() {
  local c="opencode-sandbox-$1"; shift
  if [[ "$ENGINE" == apple ]]; then container exec "$c" "$@"; else docker exec "$c" "$@"; fi
}
echo "== engine: $ENGINE"

names() { "$BIN" ls | awk 'NR > 1 && $1 != "*" && $2 != "" { print $2 }'; }
# Only config files created in our private runtime directory record ownership.
# Docker mounts the file, Apple mounts its containing directory.
owned_names() {
  local cfg name run="$XDG_RUNTIME_DIR/opencode-sandbox"
  for cfg in "$run/configs/$prefix-"*.json "$run/sandboxes/$prefix-"*/opencode.json; do
    [[ -f "$cfg" ]] || continue
    if [[ "$cfg" == "$run/configs/"* ]]; then
      name="${cfg##*/}"
      echo "${name%.json}"
    else
      name="${cfg%/opencode.json}"
      echo "${name##*/}"
    fi
  done
}
ALL=0
if [[ "${IT_DISPOSABLE_ENGINE:-}" == 1 && "${GITHUB_ACTIONS:-}" == true && -z "${IT_OWN_ONLY:-}" ]]; then
  ALL=1
fi
skip() { echo "  skip  $1 (requires a disposable CI engine)"; }
none() {
  local own
  if own="$(names | awk -v start="$prefix-" 'index($0, start) == 1')" && [[ -z "$own" ]]; then ok "$1"; else bad "$1" "$own"; fi
}

echo "== basics"
check  "version" '^opencode-sandbox [0-9]+\.[0-9]+\.[0-9]+ \(opencode ' "$BIN" version
check  "help" 'Usage: opencode-sandbox' "$BIN" help
check  "help new" '-k KEY' "$BIN" help new
refuse "unknown command" 'unknown command: nope' "$BIN" nope
refuse "an old option names its command" '--list is now: opencode-sandbox ls' "$BIN" --list
refuse "no dashboard without a terminal" 'Usage: opencode-sandbox' "$BIN"
refuse "rm without names" 'needs sandbox names' "$BIN" rm
refuse "-n needs a value" '-n needs a name' "$BIN" new -n
refuse "unknown provider" "no provider 'bogus'" "$BIN" new "$T/ws" -n "$prefix-x" -k none -p bogus
refuse "invalid name" 'invalid sandbox name' "$BIN" new "$T/ws" -n '-bad' -k none
refuse "home folder refused" 'contains your home directory' "$BIN" new "$HOME" -k none
refuse "~/.ssh refused" 'inside ~/.ssh' "$BIN" new "$HOME/.ssh" -k none
refuse "no key without a terminal" 'pass -k NAME' "$BIN" new "$T/ws" -n "$prefix-x"
if (( ALL )); then check "ls empty" 'no sandboxes' "$BIN" ls; else none "ls has none of the test's"; fi
check  "health" 'used +(Docker|gVisor|Apple container)' "$BIN" health
check  "health: API keys stay on this machine" 'api keys +stay on this machine' "$BIN" health
OPENCODE_SANDBOX_GATEWAY=off check "health: unless the gateway is off" '\(OPENCODE_SANDBOX_GATEWAY is off\)' "$BIN" health
if [[ "$ENGINE" == apple ]]; then
  DOCKER_HOST=unix:///nonexistent.sock check "health without Docker" "only sandboxes made with it need it" "$BIN" health
else
  DOCKER_HOST=unix:///nonexistent.sock refuse "health without Docker" "can't reach Docker" "$BIN" health
fi
# setup only shows what it would do, and asks first: nothing changes here.
if "$BIN" health 2>/dev/null | grep -q '^Next step'; then
  refuse "setup shows its plan and asks first" 'add -y to go ahead' "$BIN" setup
else
  check "setup has nothing to install" 'nothing to set up|unset it|the most|needs|rootless|no build' "$BIN" setup
fi

echo "== create"
cd "$T/ws"
# Two launchers contend for one name. The losing creation must leave the
# winner's disposable key and configuration usable.
"$BIN" new -n "$prefix-a" -k new -- --version >"$T/create1" 2>&1 </dev/null &
creator=$!
second=0
"$BIN" new -n "$prefix-a" -k new -- --version >"$T/create2" 2>&1 </dev/null || second=$?
first=0
wait "$creator" || first=$?
if (( first == 0 && second != 0 )); then
  winner="$T/create1"; loser="$T/create2"
else
  winner="$T/create2"; loser="$T/create1"
fi
if (( (first == 0) != (second == 0) )) && grep -qE 'opencode v?[0-9]' "$winner" && grep -q 'already exists' "$loser"; then
  ok "concurrent creates leave one sandbox"
else
  bad "concurrent creates leave one sandbox" "$(cat "$T/create1" "$T/create2")"
fi
[[ -f "$DATA/keys/$prefix-a/id_ed25519" ]] && ok "disposable key in the data folder" || bad "disposable key in the data folder"
check "create with no key" 'opencode v?[0-9]' "$BIN" new . -n "$prefix-b" -k none -- --version
check "ls" "$prefix-a +closed.*disposable" "$BIN" ls
# health says what new sandboxes run in: gVisor is used where Docker has it.
runs_in=docker; "$BIN" health 2>/dev/null | grep -q '^  boundary   gVisor' && runs_in=gvisor; [[ "$ENGINE" == apple ]] && runs_in=apple
check "ls shows what it runs in" "$prefix-a .* $runs_in " "$BIN" ls
want_rt="${EXPECT_RUNTIME:-${OPENCODE_SANDBOX_RUNTIME:-}}"
if [[ -n "$want_rt" ]]; then
  [[ "$(docker inspect -f '{{.HostConfig.Runtime}}' "opencode-sandbox-$prefix-a")" == "$want_rt" ]] \
    && ok "created with runtime $want_rt" || bad "created with runtime $want_rt"
fi
check "key" "$(cut -d' ' -f2 "$DATA/keys/$prefix-a/id_ed25519.pub" | sed 's/[+/]/./g')" "$BIN" key "$prefix-a"
refuse "key of a keyless sandbox" 'has no SSH key' "$BIN" key "$prefix-b"
refuse "create an existing name" 'already exists' "$BIN" new -n "$prefix-a" -k none

echo "== copy"
check  "cp" "copied .*extra.txt into $prefix-a" "$BIN" cp "$prefix-a" "$T/extra.txt"
refuse "cp refuses ~/.ssh" 'inside ~/.ssh' "$BIN" cp "$prefix-a" "$HOME/.ssh"
refuse "cp refuses the key folder" 'disposable keys' "$BIN" cp "$prefix-a" "$DATA/keys"
cd "$T/out"
check  "get" "copied $prefix-a:/workspace/sub" "$BIN" get "$prefix-a" a.txt extra.txt sub
[[ "$(cat "$T/out/a.txt" "$T/out/extra.txt")" == $'hello\nextra' && -d "$T/out/sub" ]] && ok "get contents" || bad "get contents"
refuse "get never overwrites" 'already exists' "$BIN" get "$prefix-a" a.txt
refuse "get needs a name" 'name a file or folder' "$BIN" get "$prefix-a" /
cd "$T/ws"

echo "== open and agents"
check  "open NAME" 'opencode v?[0-9]' "$BIN" open "$prefix-b"
refuse "open without a name or terminal" 'open needs a sandbox name' "$BIN" open
check  "agents" 'no sandbox agents running|\(' "$BIN" agents
# (stopping every agent would cut SSH in sandboxes of yours that are open)
if (( ALL )); then check "agents stop" 'all sandbox ssh-agents stopped' "$BIN" agents stop; else skip "agents stop"; fi

echo "== on a terminal"
rm -f "$DATA/known_hosts"
# (Afterwards, on the same terminal: is it still in blocking mode? An
# engine's client may leave it otherwise, and what's drawn next is cut short.)
cat >"$T/blocking.py" <<'EOF'
import fcntl, os
print("terminal:", "NON-BLOCKING" if fcntl.fcntl(0, fcntl.F_GETFL) & os.O_NONBLOCK else "blocking")
EOF
# new opens the dashboard's form, filled in with what it was given; ctrl+s
# creates the sandbox, its new key is shown, enter opens it, and once
# opencode is done the dashboard is back.
out="$(OPENCODE_SANDBOX_SEED_HOSTS="github.com" pty "ctrl-s wait wait wait wait enter wait wait wait q" bash -c "\"$BIN\" new -n $prefix-c -- --version; python3 \"$T/blocking.py\"" 2>&1)"
grep -q 'Folder to copy' <<<"$out" && grep -q 'SSH key' <<<"$out" && grep -q "New disposable SSH key for .$prefix-c." <<<"$out" \
  && grep -qE 'opencode v?[0-9]' <<<"$out" && ok "new opens the form, and the sandbox from there" || bad "new opens the form, and the sandbox from there" "$(tail -c 3000 <<<"$out")"
grep -q 'terminal: blocking' <<<"$out" && ok "the terminal is left in blocking mode" || bad "the terminal is left in blocking mode" "$(tail -c 600 <<<"$out")"
if ssh-keygen -F github.com -f "$HOME/.ssh/known_hosts" >/dev/null 2>&1; then
  [[ -s "$DATA/known_hosts" ]] && ok "seed hosts" || bad "seed hosts"
fi
# The providers, picked in the form: past the folder, the name and the key
# (filled in), both are selected.
out="$(OPENCODE_SANDBOX_CONFIG="$T/two.json" pty "enter enter enter space down space ctrl-s wait wait wait wait q" "$BIN" new -n "$prefix-d" -k none -- --version 2>&1)"
grep -q 'Providers the sandbox may use' <<<"$out" && grep -qE 'opencode v?[0-9]' <<<"$out" && ok "providers picked in the form" || bad "providers picked in the form" "$(tail -c 3000 <<<"$out")"
check "both providers chosen" "$prefix-d .*(p1,p2|p2,p1)" "$BIN" ls
if (( ALL )); then
  out="$(pty "enter" "$BIN" open 2>&1)"
  grep -q 'Open which sandbox' <<<"$out" && grep -q 'opening sandbox' <<<"$out" && ok "sandbox picker" || bad "sandbox picker" "$out"
else
  skip "sandbox picker"
fi
# The dashboard: the list, the health report and back, the new-sandbox form
# and back without creating one, then quit.
listed="$(names | grep -c . || true)"
out="$(pty "h wait esc n wait esc q" "$BIN" 2>&1)"
grep -q "Sandboxes ($listed)" <<<"$out" && grep -q "$prefix-d" <<<"$out" && grep -q 'How a new sandbox is isolated' <<<"$out" \
  && grep -q 'a copy of your folder · a key of its own · no API keys' <<<"$out" \
  && ok "dashboard" || bad "dashboard" "$(tail -c 3000 <<<"$out")"
grep -q 'Folder to copy' <<<"$out" && grep -q 'no sandbox created' <<<"$out" \
  && ok "dashboard: esc leaves the new-sandbox form" || bad "dashboard: esc leaves the new-sandbox form" "$(tail -c 3000 <<<"$out")"
[[ "$(names | grep -c "^$prefix-")" == 4 ]] && ok "the form created nothing" || bad "the form created nothing" "$("$BIN" ls)"

echo "== the gateway, and closing the terminal"
pty "" "$BIN" new -y -n "$prefix-h" -k none --memory 2g --cpus 2 >/dev/null 2>&1 &
job=$!
for _ in $(seq 60); do [[ "$(state "opencode-sandbox-$prefix-h")" == running ]] && break; sleep 1; done
# The sandbox's opencode config and what it was started with: the real key is
# in neither, and the provider's address is the gateway inside the sandbox.
CFG='"${OPENCODE_CONFIG:-$HOME/.config/opencode/opencode.json}"'
out="$(xc "$prefix-h" sh -c "cat $CFG; echo; env" 2>&1)"
grep -q '"baseURL": "http://127.0.0.1:17872/provider/p1"' <<<"$out" && ! grep -q "$REAL_KEY" <<<"$out" \
  && ok "the API key isn't in the sandbox" || bad "the API key isn't in the sandbox" "$(sed "s/$REAL_KEY/<THE REAL KEY>/g" <<<"$out" | head -30)"
# Nor is the header your config sets for an MCP server, or the server's address.
grep -q '"url": "http://127.0.0.1:17872/mcp/tools"' <<<"$out" && ! grep -q "$MCP_KEY" <<<"$out" \
  && ok "an MCP server's secret isn't in the sandbox" || bad "an MCP server's secret isn't in the sandbox" "$(sed "s/$MCP_KEY/<THE REAL SECRET>/g" <<<"$out" | head -30)"
# A request as opencode makes it, with what its config has for a key.
auth="-H \"Authorization: Bearer \$(jq -r .provider.p1.options.apiKey $CFG)\""
: >"$T/provider.log"
out="$(xc "$prefix-h" sh -c "curl -sS -m 20 $auth http://127.0.0.1:17872/provider/p1/models" 2>&1)"
grep -q '"id": "m1"' <<<"$out" && grep -q "\"authorization\": \"Bearer $REAL_KEY\"" "$T/provider.log" \
  && ok "the gateway puts the key into a request" || bad "the gateway puts the key into a request" "$out"$'\n'"$(cat "$T/provider.log")"
# An address as a sandbox's config had it before 0.13.0 still works.
check "an older config's address is served too" '"id": "m1"' xc "$prefix-h" sh -c "curl -sS -m 20 $auth http://127.0.0.1:17872/p1/models"
# The MCP server, as opencode asks it: with what its config has for the header.
: >"$T/provider.log"
mcp="-H \"X-Mcp-Key: \$(jq -r '.mcp.tools.headers[\"X-Mcp-Key\"]' $CFG)\" -H 'Content-Type: application/json'"
out="$(xc "$prefix-h" sh -c "curl -sS -m 20 $mcp -d '{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\"}' http://127.0.0.1:17872/mcp/tools" 2>&1)"
grep -q '"name": "echo"' <<<"$out" && grep -q "\"path\": \"/mcp\", \"headers\": {.*\"x-mcp-key\": \"$MCP_KEY\"" "$T/provider.log" \
  && ok "the gateway puts an MCP server's header into a request" || bad "the gateway puts an MCP server's header into a request" "$out"$'\n'"$(cat "$T/provider.log")"
# Ending a session is a DELETE: passed on to an MCP server, never to a provider.
out="$(xc "$prefix-h" sh -c "curl -sS -m 20 -o /dev/null -w '%{http_code} ' -X DELETE $mcp http://127.0.0.1:17872/mcp/tools
  curl -sS -m 20 -o /dev/null -w '%{http_code} ' -X DELETE $auth http://127.0.0.1:17872/provider/p1/models
  curl -sS -m 20 -o /dev/null -w '%{http_code}' $mcp http://127.0.0.1:17872/mcp/nope" 2>&1)"
[[ "$out" == "200 405 404" ]] && ok "DELETE reaches an MCP server only" || bad "DELETE reaches an MCP server only" "$out"
out="$(xc "$prefix-h" sh -c "curl -sS -m 20 -N $auth -H 'Content-Type: application/json' -d '{\"model\":\"m1\",\"stream\":true}' http://127.0.0.1:17872/provider/p1/chat/completions" 2>&1)"
grep -q 'data: \[DONE\]' <<<"$out" && ok "an answer is streamed back" || bad "an answer is streamed back" "$(tail -c 300 <<<"$out")"$'\n'"$(gwlog "$prefix-h")"
# The key goes into the header keys travel in and nowhere else, and only to
# this sandbox's provider.
: >"$T/provider.log"
out="$(xc "$prefix-h" sh -c "curl -sS -m 20 -o /dev/null -H 'Authorization: Bearer nope' -H \"X-Debug: \$(jq -r .provider.p1.options.apiKey $CFG)\" http://127.0.0.1:17872/provider/p1/models
  curl -sS -m 20 -o /dev/null -w '%{http_code} ' --path-as-is http://127.0.0.1:17872/provider/p1/../x
  curl -sS -m 20 -o /dev/null -w '%{http_code} ' http://127.0.0.1:17872/provider/p2/models
  curl -sS -m 20 -o /dev/null -w '%{http_code}' -X TRACE $auth http://127.0.0.1:17872/provider/p1/models" 2>&1)"
[[ "$out" == "400 404 405" ]] && grep -q '"Bearer nope"' "$T/provider.log" && ! grep -q "$REAL_KEY" "$T/provider.log" \
  && ok "the key goes nowhere else" || bad "the key goes nowhere else" "$out"$'\n'"$(cat "$T/provider.log")"
pgrep -f -- "$BIN --internal-gateway $prefix-h" >/dev/null && ok "its gateway runs while it's open" || bad "its gateway runs while it's open"
# Its limits (2 GB, 2 CPUs), seen from inside: what its cgroup may use
# (Docker), or all there is where it has a kernel of its own (gVisor, a VM).
out="$(xc "$prefix-h" sh -c 'cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/memory/memory.limit_in_bytes 2>/dev/null
  awk "/MemTotal/ { print \$2 }" /proc/meminfo; echo; cat /sys/fs/cgroup/cpu.max 2>/dev/null; nproc' 2>&1)"
mem="${out%%$'\n\n'*}" cpu="${out#*$'\n\n'}" held=0
for v in $mem; do [[ "$v" =~ ^[0-9]+$ ]] && (( v == 2147483648 || (v > 1048576 && v <= 2097152) )) && held=1; done
(( held )) && ok "inside, it has no more memory than its limit" || bad "inside, it has no more memory than its limit" "$out"
grep -qxE '200000 100000|2' <<<"$cpu" && ok "nor more CPUs" || bad "nor more CPUs" "$out"
pid="$(pgrep -f -- "$BIN new -y -n $prefix-h" | head -1)"
if [[ -n "$pid" ]]; then
  kill -HUP "$pid"
  for _ in $(seq 30); do [[ "$(state "opencode-sandbox-$prefix-h")" == exited ]] && break; sleep 1; done
  [[ "$(state "opencode-sandbox-$prefix-h")" == exited ]] && ok "hangup stops the sandbox" || bad "hangup stops the sandbox"
else
  bad "hangup test: launcher not found"
fi
wait "$job" 2>/dev/null
for _ in $(seq 20); do pgrep -f -- "$BIN --internal-gateway $prefix-h" >/dev/null || break; sleep 0.5; done
pgrep -f -- "$BIN --internal-gateway $prefix-h" >/dev/null && bad "its gateway ends with it" || ok "its gateway ends with it"
# opencode itself, asking the provider one question through the gateway.
: >"$T/provider.log"
check "opencode reaches its provider" 'the gateway works' "$BIN" new -n "$prefix-q" -k none -- run hello
grep -q "\"path\": \"/v1/chat/completions\", \"headers\": {\"authorization\": \"Bearer $REAL_KEY\"" "$T/provider.log" \
  && ok "with the key put in on this machine" || bad "with the key put in on this machine" "$(cat "$T/provider.log")"
grep -q "\"method\": \"POST\", \"path\": \"/mcp\", \"headers\": {.*\"x-mcp-key\": \"$MCP_KEY\"" "$T/provider.log" \
  && ok "opencode reaches its MCP server the same way" || bad "opencode reaches its MCP server the same way" "$(cat "$T/provider.log")"
# Without a gateway, as before 0.9.0, the key is in the sandbox: ls says so.
OPENCODE_SANDBOX_GATEWAY=off check "create without a gateway" 'opencode v?[0-9]' "$BIN" new -n "$prefix-k" -k none -- --version
check "ls marks an API key stored inside" "$prefix-k .* p1\* " "$BIN" ls
check "ls: and only there" "$prefix-q .* p1 " "$BIN" ls
check "ls explains the mark" "\* an API key or an MCP server's secret is stored inside the sandbox" "$BIN" ls
# An MCP server that runs inside a sandbox takes its secrets with it: health
# says which; and how many servers' secrets stay behind the gateway.
OPENCODE_SANDBOX_CONFIG="$T/local.json" check "health names an MCP server's secret that goes in" \
  'Except a secret of MCP server files, which goes into the sandbox: it runs inside the sandbox, with FILES_TOKEN in its environment' flat "$BIN" health
check "health counts the MCP servers behind the gateway" 'So do the headers and address of 1 MCP server in your opencode config' flat "$BIN" health

echo "== dot files"
# What often holds secrets is named before a folder is copied; what never
# does (.gitignore) isn't. On a terminal, it waits for enter first.
mkdir -p "$T/dots/app" && echo 'KEY=1' >"$T/dots/.env" && echo 'x' >"$T/dots/.gitignore" && echo 'KEY=2' >"$T/dots/app/.env.local"
out="$("$BIN" new "$T/dots" -n "$prefix-e" -k none -- --version 2>&1 </dev/null)"
grep -q 'has dot files, which often hold secrets.*: \.env, app/\.env\.local\. Anything' <<<"$out" && ! grep -q 'gitignore' <<<"$out" && grep -qE 'opencode v?[0-9]' <<<"$out" \
  && ok "new names the dot files it copies" || bad "new names the dot files it copies" "$out"
out="$("$BIN" new "$T/ws" -n "$prefix-f" -k none -- --version 2>&1 </dev/null)"
grep -q 'dot files' <<<"$out" && bad "no warning without dot files" "$out" || ok "no warning without dot files"
out="$(pty "wait ctrl-s wait wait wait q" "$BIN" new "$T/dots" -n "$prefix-g" -k none -- --version 2>&1)"
grep -q 'its dot files too, which often hold secrets' <<<"$out" && grep -qE 'opencode v?[0-9]' <<<"$out" \
  && ok "on a terminal, the form names them first" || bad "on a terminal, the form names them first" "$(tail -c 3000 <<<"$out")"
check "cp names them too" 'is a dot file, which often holds secrets' "$BIN" cp "$prefix-f" "$T/dots/.env"

echo "== nothing copied"
# --empty: an empty /workspace, though this runs in a folder with a.txt in
# it; files can still be copied in later.
mkdir -p "$T/out2"
out="$("$BIN" new --empty -n "$prefix-z" -k none -- --version 2>&1 </dev/null)"
grep -q "created sandbox '$prefix-z', with nothing copied into it" <<<"$out" && grep -qE 'opencode v?[0-9]' <<<"$out" \
  && ok "a sandbox with no folder" || bad "a sandbox with no folder" "$out"
check "ls says where it's from" "$prefix-z .* nothing *$" "$BIN" ls
cd "$T/out2"
refuse "nothing was copied" 'could not copy' "$BIN" get "$prefix-z" a.txt
check "files can be copied in later" "copied .*extra.txt into $prefix-z" "$BIN" cp "$prefix-z" "$T/extra.txt"
check "and out again" "copied $prefix-z:/workspace/extra.txt" "$BIN" get "$prefix-z" extra.txt
cd "$T/ws"
refuse "a folder and --empty at once" 'or --empty, not both' "$BIN" new "$T/ws" --empty -n "$prefix-x" -k none
out="$(pty "" "$BIN" new -y "$T/ws" -n "$prefix-x" 2>&1)"
grep -q 'with -y nothing is asked: pass -k NAME' <<<"$out" && ok "-y asks nothing: it needs a key" || bad "-y asks nothing: it needs a key" "$out"

echo "== without a network, and where it runs"
# No network: opencode still reaches its provider, through the gateway, and
# needs no SSH key (none is asked for, even without a terminal).
: >"$T/provider.log"
check "a sandbox without a network reaches its provider" 'the gateway works' "$BIN" new "$T/ws" -n "$prefix-m" --network none -- run hello
grep -q "\"authorization\": \"Bearer $REAL_KEY\"" "$T/provider.log" && ok "through the gateway" || bad "through the gateway" "$(cat "$T/provider.log")"
if [[ "$ENGINE" == apple ]]; then
  container inspect "opencode-sandbox-$prefix-m" | tr -d ' \n' | grep -q '"networks":\[\]' && ok "it is on no network" || bad "it is on no network"
else
  [[ "$(docker inspect -f '{{.HostConfig.NetworkMode}}' "opencode-sandbox-$prefix-m")" == none ]] && ok "it is on no network" || bad "it is on no network"
fi
check "ls shows that" "$prefix-m .* none +none " "$BIN" ls
check "ls: the others are open" "$prefix-q .* open " "$BIN" ls
OPENCODE_SANDBOX_NETWORK=none check "none can be the default" 'opencode v?[0-9]' "$BIN" new "$T/ws" -n "$prefix-o" -- --version
check "ls shows the default's too" "$prefix-o .* none +none " "$BIN" ls
OPENCODE_SANDBOX_NETWORK=none check "health names the default" 'network +none \(OPENCODE_SANDBOX_NETWORK\)' "$BIN" health
refuse "no SSH key without a network" 'gets no SSH key' "$BIN" new "$T/ws" -n "$prefix-x" --network none -k new
refuse "no network without the gateway" 'with the gateway off' "$BIN" new "$T/ws" -n "$prefix-x" --network none --gateway off
refuse "an unknown network" 'must be open, filtered or none' "$BIN" new "$T/ws" -n "$prefix-x" --network lan -k none
refuse "an unknown engine" '--engine must be docker or apple' "$BIN" new "$T/ws" -n "$prefix-x" --engine podman -k none
refuse "an unknown gateway choice" '--gateway must be on or off' "$BIN" new "$T/ws" -n "$prefix-x" --gateway maybe -k none
# Where it runs, asked for: the engine in use, by name; and in Docker a runtime.
check "the engine asked for" 'opencode v?[0-9]' "$BIN" new "$T/ws" -n "$prefix-r" --engine "$ENGINE" --gateway off -k none -- --version
check "ls: and without a gateway, as asked" "$prefix-r .* p1\* " "$BIN" ls
if [[ "$ENGINE" == apple ]]; then
  refuse "a Docker runtime where it goes to Apple container" '--runtime runc chooses a Docker runtime' "$BIN" new "$T/ws" -n "$prefix-x" --runtime runc -k none
else
  check "the runtime asked for" 'opencode v?[0-9]' "$BIN" new "$T/ws" -n "$prefix-s" --runtime runc -k none -- --version
  [[ "$(docker inspect -f '{{.HostConfig.Runtime}}' "opencode-sandbox-$prefix-s")" == runc ]] && ok "created with it" || bad "created with it"
  refuse "a runtime Docker hasn't" '--runtime nope, but Docker has no runtime by that name' "$BIN" new "$T/ws" -n "$prefix-x" --runtime nope -k none
fi

echo "== a filtered network"
# No network of its own: what it reaches, it reaches through the gateway, by
# its list. The stand-in provider on this machine is the host to reach: by
# its address (127.0.0.1) and by a name that leads there (localhost).
PP="$(cat "$T/provider.port")"
pty "" "$BIN" new -y -n "$prefix-n" -k none --network filtered >/dev/null 2>&1 &
job=$!
for _ in $(seq 60); do [[ "$(state "opencode-sandbox-$prefix-n")" == running ]] && break; sleep 1; done
for _ in $(seq 40); do pgrep -f -- "$BIN --internal-gateway $prefix-n" >/dev/null && break; sleep 0.5; done
# web URL: what a program in the sandbox gets for it: the status, then what
# was answered. (--noproxy '': this machine's address is the one address
# programs there keep for themselves.)
# What curl says goes to files there and is put together in the sandbox:
# its two outputs, read from here as they come, can arrive in pieces and in
# either order.
web() {
  xc "$prefix-n" sh -c ": >/tmp/web.out
    code=\$(curl -sS -m 20 --noproxy '' -o /tmp/web.out -w '%{http_code}' $* 2>/tmp/web.err)
    echo \"\$code \$(cat /tmp/web.out /tmp/web.err)\"" 2>&1
}
if [[ "$ENGINE" == apple ]]; then
  container inspect "opencode-sandbox-$prefix-n" | tr -d ' \n' | grep -q '"networks":\[\]' && ok "it is on no network of its own" || bad "it is on no network of its own"
else
  [[ "$(docker inspect -f '{{.HostConfig.NetworkMode}}' "opencode-sandbox-$prefix-n")" == none ]] && ok "it is on no network of its own" || bad "it is on no network of its own"
fi
check "its programs are pointed at the gateway" '^http://127.0.0.1:17872 http://127.0.0.1:17872 127.0.0.1,localhost 17872$' \
  xc "$prefix-n" sh -c 'echo $HTTPS_PROXY $http_proxy $NO_PROXY $OPENCODE_SANDBOX_PROXY'
check "ls shows its network" "$prefix-n .* filtered " "$BIN" ls
check "nothing is on its list yet" 'nothing else' "$BIN" net "$prefix-n"
# A host on no list: refused, with how to allow it, and written down.
out="$(web "http://127.0.0.1:$PP/v1/models")"
[[ "$out" == "403 opencode-sandbox: 127.0.0.1:$PP isn't on the list of hosts sandbox '$prefix-n' may reach; on your machine, \`opencode-sandbox allow $prefix-n 127.0.0.1:$PP\` adds it" ]] \
  && ok "a host on no list is refused, and how to allow it is said" || bad "a host on no list is refused, and how to allow it is said" "$out"
check "what was refused is written down" "127.0.0.1:$PP +once, .*: it's on no list" "$BIN" net "$prefix-n"
# A name that leads to this machine isn't enough to reach it.
check "allow a name" "sandbox '$prefix-n' may reach localhost:$PP" "$BIN" allow "$prefix-n" "localhost:$PP"
out="$(web "http://localhost:$PP/v1/models")"
grep -qE "^403 opencode-sandbox: localhost leads to [0-9a-f.:]+, which isn't on the internet .*only a rule that names the address allows that" <<<"$out" \
  && ok "a name that leads to this machine isn't enough" || bad "a name that leads to this machine isn't enough" "$out"
# A rule that names the address is: at once, while the sandbox is open.
: >"$T/provider.log"
check "allow an address" "sandbox '$prefix-n' may reach 127.0.0.1:$PP" "$BIN" allow "$prefix-n" "127.0.0.1:$PP"
out="$(web "http://127.0.0.1:$PP/v1/models")"
grep -q '^200 .*"id": "m1"' <<<"$out" && grep -q '"path": "/v1/models"' "$T/provider.log" \
  && ok "an allowed address is reached, at once" || bad "an allowed address is reached, at once" "$out"
check "and by the name that leads there" '^200 ' web "http://localhost:$PP/v1/models"
# A tunnel, as for HTTPS and ssh (curl -p asks for one).
check "a tunnel to an allowed host" '^200 .*"id": "m1"' web -p "http://127.0.0.1:$PP/v1/models"
"$BIN" net "$prefix-n" 2>&1 | grep -qE "127.0.0.1:$PP +(once|[0-9]+ times)" && bad "what is allowed since isn't listed as refused any more" "$("$BIN" net "$prefix-n" 2>&1)" \
  || ok "what is allowed since isn't listed as refused any more"
# Denied wins, at once too.
check "deny" "sandbox '$prefix-n' is denied 127.0.0.1:$PP" "$BIN" deny "$prefix-n" "127.0.0.1:$PP"
out="$(web "http://127.0.0.1:$PP/v1/models")"
[[ "$out" == "403 opencode-sandbox: 127.0.0.1:$PP is denied to sandbox '$prefix-n' (rule 127.0.0.1:$PP)" ]] && ok "a denied host is refused again" || bad "a denied host is refused again" "$out"
check "a tunnel to it is refused too" 'CONNECT tunnel failed, response 403' web -p "http://127.0.0.1:$PP/v1/models"
out="$("$BIN" net "$prefix-n" 2>&1)"
grep -q "^  localhost:$PP\$" <<<"$out" && grep -q 'denied, whatever else allows it' <<<"$out" && grep -qE "127.0.0.1:$PP +[0-9]+ times, .*: a rule denies it" <<<"$out" \
  && ok "net shows the list, the denials and what was refused" || bad "net shows the list, the denials and what was refused" "$out"
# ssh can't use a proxy by itself: it leaves through the gateway too, and
# says why a host can't be reached.
out="$(xc "$prefix-n" ssh -o BatchMode=yes -o ConnectTimeout=15 git@ssh-blocked.test true 2>&1)"
grep -q "ssh-blocked.test isn't on the list of hosts sandbox '$prefix-n' may reach" <<<"$out" && ok "ssh says which host isn't on the list" || bad "ssh says which host isn't on the list" "$out"
check "and that is written down too" 'ssh-blocked.test +once' "$BIN" net "$prefix-n"
# The provider is still reached through the gateway, whatever the list says.
auth="-H \"Authorization: Bearer \$(jq -r .provider.p1.options.apiKey $CFG)\""
check "its provider needs no rule" '"id": "m1"' xc "$prefix-n" sh -c "curl -sS -m 20 $auth http://127.0.0.1:17872/provider/p1/models"
# Its tripwire: the host only a decoy credential names is never reached.
check "a connection to the host of a decoy is refused" 'CONNECT tunnel failed, response 403' web -p "https://nexus.internal/"
check "and caught" 'its host\) in a connection to nexus.internal:443' "$BIN" tripwire "$prefix-n"
pid="$(pgrep -f -- "$BIN new -y -n $prefix-n" | head -1)"
[[ -z "$pid" ]] || kill -HUP "$pid"
wait "$job" 2>/dev/null
# opencode itself, with a filtered network.
check "opencode reaches its provider with a filtered network" 'the gateway works' "$BIN" new "$T/ws" -n "$prefix-v" -k none --network filtered -- run hello
# A list from the start; and a list is what makes a network filtered.
check "a sandbox with a list from the start" 'opencode v?[0-9]' "$BIN" new "$T/ws" -n "$prefix-w" -k none --allow github,example.com:8443 --allow '*.corp.example' -- --version
check "its network is filtered" "$prefix-w .* filtered " "$BIN" ls
out="$("$BIN" net "$prefix-w" 2>&1)"
grep -q 'github, a built-in list: git, the API and release downloads of github.com' <<<"$out" && grep -q '^  example.com:8443$' <<<"$out" \
  && grep -q '^  \*.corp.example (ports 443, 80 and 22)$' <<<"$out" && ok "net shows its list" || bad "net shows its list" "$out"
check "a built-in list is taken off by name" "no longer has the built-in list github" "$BIN" deny "$prefix-w" github
[[ -s "$DATA/net/$prefix-w/policy.json" ]] && ok "its rules are kept with opencode-sandbox's data" || bad "its rules are kept with opencode-sandbox's data"
"$BIN" rm "$prefix-w" >/dev/null 2>&1
[[ ! -e "$DATA/net/$prefix-w" ]] && ok "and deleted with it" || bad "and deleted with it"
OPENCODE_SANDBOX_NETWORK=filtered check "health names a filtered network as the default" 'network +filtered \(OPENCODE_SANDBOX_NETWORK\)' "$BIN" health
refuse "a list of most of the internet" 'most of the internet' "$BIN" new "$T/ws" -n "$prefix-x" -k none --allow '*.com'
refuse "a page's address as a host" 'a rule is a host, not an address of a page' "$BIN" new "$T/ws" -n "$prefix-x" -k none --allow https://example.com/x
refuse "a list without a filtered network" "with --network open there's no such list" "$BIN" new "$T/ws" -n "$prefix-x" -k none --network open --allow github
refuse "a filtered network without the gateway" 'reaches everything through the gateway' "$BIN" new "$T/ws" -n "$prefix-x" -k none --network filtered --gateway off
refuse "rules for a sandbox whose network is open" "has no list of hosts: its network is open" "$BIN" allow "$prefix-q" github
refuse "rules for a sandbox that isn't there" "no sandbox named '$prefix-nope'" "$BIN" net "$prefix-nope"

echo "== the tripwire"
# Decoy credentials in a new sandbox's home, planted by its gateway as it
# opens; a request that carries one out is refused, and what was caught is
# written down.
pty "" "$BIN" new -y -n "$prefix-t" -k none >/dev/null 2>&1 &
job=$!
for _ in $(seq 60); do [[ "$(state "opencode-sandbox-$prefix-t")" == running ]] && break; sleep 1; done
for _ in $(seq 40); do xc "$prefix-t" test -s /home/agent/.npmrc 2>/dev/null && break; sleep 0.5; done
out="$(xc "$prefix-t" sh -c 'cd && stat -c "%n %a %U" .aws/credentials .git-credentials .netrc .npmrc .aws' 2>&1)"
[[ "$out" == $'.aws/credentials 600 agent\n.git-credentials 600 agent\n.netrc 600 agent\n.npmrc 600 agent\n.aws 700 agent' ]] \
  && ok "decoys are planted in its home, for its user only" || bad "decoys are planted in its home, for its user only" "$out"
secret="$(xc "$prefix-t" sh -c "sed -n 's/^aws_secret_access_key = //p' ~/.aws/credentials" 2>&1)"
out="$(xc "$prefix-t" sh -c "cat $CFG; echo; env" 2>&1)"
[[ ${#secret} == 40 ]] && ! grep -q "$secret" <<<"$out" && ok "nor are they in its config or its environment" || bad "nor are they in its config or its environment" "${#secret}"
# git, npm and the rest don't use them.
check "git has no credential helper to use one" '^$' xc "$prefix-t" sh -c 'git config --get credential.helper; true'
# The agent reads a decoy, and it goes back to the model in the next request.
said() { xc "$prefix-t" sh -c "$1 | curl -sS -m 20 $2 -H 'Content-Type: application/json' -d @- -w '\n%{http_code}' http://127.0.0.1:17872/$3" 2>&1; }
out="$(said "jq -Rs '{model:\"m1\",messages:[{role:\"tool\",content:.}]}' ~/.aws/credentials" "$auth" provider/p1/chat/completions)"
[[ "${out##*$'\n'}" == 403 ]] && grep -q "a request to provider 'p1' carried a decoy credential planted in this sandbox (~/.aws/credentials), so it wasn't passed on" <<<"$out" \
  && ok "a request that carries a decoy is refused, and the sandbox is told why" || bad "a request that carries a decoy is refused, and the sandbox is told why" "$out"
# Encoded, to an MCP server.
out="$(said "base64 -w0 ~/.netrc | jq -Rs '{jsonrpc:\"2.0\",id:1,method:\"tools/call\",params:{text:.}}'" "$mcp" mcp/tools)"
[[ "${out##*$'\n'}" == 403 ]] && grep -q "(~/.netrc) in base64, so it wasn't passed on" <<<"$out" \
  && ok "in base64 too, to an MCP server" || bad "in base64 too, to an MCP server" "$out"
check "the rest still goes through" '"id": "m1"' xc "$prefix-t" sh -c "curl -sS -m 20 $auth http://127.0.0.1:17872/provider/p1/models"
check "ls names the sandbox" "\* sandbox '$prefix-t': a decoy credential was caught leaving it twice \(see: opencode-sandbox tripwire $prefix-t\)" "$BIN" ls
out="$("$BIN" tripwire "$prefix-t" 2>&1)"
grep -qE "^  ~/.aws/credentials +an AWS secret key$" <<<"$out" && grep -q '^caught twice:' <<<"$out" \
  && grep -q "~/.netrc (base64) in a request to MCP server 'tools'" <<<"$out" && grep -q "~/.aws/credentials in a request to provider 'p1'" <<<"$out" \
  && ok "tripwire shows the decoys and what was caught" || bad "tripwire shows the decoys and what was caught" "$out"
check "what was caught can be forgotten" "forgot what sandbox '$prefix-t''s tripwire caught" "$BIN" tripwire "$prefix-t" --clear
check "and is" 'nothing was caught' "$BIN" tripwire "$prefix-t"
pid="$(pgrep -f -- "$BIN new -y -n $prefix-t" | head -1)"
[[ -z "$pid" ]] || kill -HUP "$pid"
wait "$job" 2>/dev/null
# Stopped, where it's asked for.
pty "" "$BIN" new -y -n "$prefix-y" -k none --tripwire stop >/dev/null 2>&1 &
job=$!
for _ in $(seq 60); do [[ "$(state "opencode-sandbox-$prefix-y")" == running ]] && break; sleep 1; done
for _ in $(seq 40); do xc "$prefix-y" test -s /home/agent/.npmrc 2>/dev/null && break; sleep 0.5; done
xc "$prefix-y" sh -c "jq -Rs '{messages:[.]}' ~/.git-credentials | curl -sS -m 20 $auth -H 'Content-Type: application/json' -d @- http://127.0.0.1:17872/provider/p1/chat/completions" >/dev/null 2>&1
for _ in $(seq 30); do [[ "$(state "opencode-sandbox-$prefix-y")" != running ]] && break; sleep 1; done
[[ "$(state "opencode-sandbox-$prefix-y")" == exited ]] && ok "with --tripwire stop, the sandbox is stopped" || bad "with --tripwire stop, the sandbox is stopped" "$(state "opencode-sandbox-$prefix-y")"
wait "$job" 2>/dev/null
check "and tripwire says so" 'and the sandbox is stopped' "$BIN" tripwire "$prefix-y"
check "none, where asked" 'opencode v?[0-9]' "$BIN" new "$T/ws" -n "$prefix-p" -k none --tripwire off -- --version
check "and it says so" "sandbox '$prefix-p' has no tripwire" "$BIN" tripwire "$prefix-p"
check "health names it" 'tripwire +decoy credentials in its home \(~/.aws/credentials' flat "$BIN" health
refuse "an unknown tripwire" '--tripwire must be on, stop or off' "$BIN" new "$T/ws" -n "$prefix-x" -k none --tripwire loud
refuse "a tripwire without the gateway" 'the tripwire is watched by the gateway' "$BIN" new "$T/ws" -n "$prefix-x" -k none --gateway off --tripwire on

echo "== limits"
# What the engine holds a sandbox to: memory in MiB, then CPUs.
limits() {
  if [[ "$ENGINE" == apple ]]; then
    container inspect "opencode-sandbox-$1" | python3 -c 'import json, sys
r = json.load(sys.stdin)[0]["configuration"]["resources"]
print(r["memoryInBytes"] >> 20, r["cpus"])'
  else
    docker inspect -f '{{.HostConfig.Memory}} {{.HostConfig.NanoCpus}}' "opencode-sandbox-$1" | awk '{ print $1 / 1048576, $2 / 1e9 }'
  fi
}
# What the engine has, and so what a sandbox gets by itself: 4 GB and 4
# CPUs, or all there is where that's less.
if [[ "$ENGINE" == apple ]]; then
  HAS_CPUS="$(sysctl -n hw.ncpu)" HAS_MB="$(( $(sysctl -n hw.memsize) / 1048576 ))"
else
  read -r HAS_CPUS HAS_MB < <(docker info --format '{{.NCPU}} {{.MemTotal}}' | awk '{ print $1, int($2 / 1048576) }')
fi
USUAL="$(( HAS_MB < 4096 ? HAS_MB : 4096 )) $(( HAS_CPUS < 4 ? HAS_CPUS : 4 ))"
[[ "$(limits "$prefix-r")" == "$USUAL" ]] && ok "a sandbox may use 4 GB and 4 CPUs, or all its engine has ($USUAL)" || bad "the usual limits ($USUAL)" "$(limits "$prefix-r")"
check "the limits asked for" 'opencode v?[0-9]' "$BIN" new "$T/ws" -n "$prefix-l" -k none --memory 1g --cpus 1 -- --version
[[ "$(limits "$prefix-l")" == "1024 1" ]] && ok "the engine holds it to them" || bad "the engine holds it to them" "$(limits "$prefix-l")"
# The dashboard's form shows every option; one is changed (memory), the rest
# left, and ctrl+s creates the sandbox from there.
pty "n wait ctrl-u enter $prefix-ui enter enter enter enter enter enter enter 1g ctrl-s wait wait wait wait wait esc wait q" "$BIN" >"$T/form.out" 2>&1
grep -q 'opencode arguments' "$T/form.out" && ok "the form shows every option" || bad "the form shows every option" "$(tail -c 2000 "$T/form.out")"
[[ "$(limits "$prefix-ui")" == "1024 $(( HAS_CPUS < 4 ? HAS_CPUS : 4 ))" ]] && ok "a sandbox made from it gets what was set there" || bad "a sandbox made from it gets what was set there" "$(limits "$prefix-ui")"
check "and nothing copied, as the folder was left empty" "$prefix-ui .* nothing" "$BIN" ls
if [[ "$ENGINE" != apple ]]; then
  # No swap to spill into: memory and swap together are capped at the same.
  [[ "$(docker inspect -f '{{.HostConfig.MemorySwap}}' "opencode-sandbox-$prefix-l")" == 1073741824 ]] && ok "and it has no swap" || bad "and it has no swap"
fi
# More than there is: all there is, and it says so.
out="$("$BIN" new "$T/ws" -n "$prefix-u" -k none --memory 4096g --cpus 4096 -- --version 2>&1 </dev/null)"
grep -q "has $HAS_CPUS CPUs, so that is this sandbox's limit, not 4096" <<<"$out" && grep -q "of memory, so that is this sandbox's limit, not 4096 GB" <<<"$out" \
  && ok "more than the engine has is said to be less" || bad "more than the engine has is said to be less" "$out"
[[ "$(limits "$prefix-u")" == "$HAS_MB $HAS_CPUS" ]] && ok "and is all the engine has" || bad "and is all the engine has" "$(limits "$prefix-u")"
OPENCODE_SANDBOX_MEMORY=2g OPENCODE_SANDBOX_CPUS=1 check "health names the limits of new sandboxes" '2 GB of memory, 1 CPU \(' flat "$BIN" health
refuse "memory without a unit" "isn't an amount of memory; say it like 8g or 512m" "$BIN" new "$T/ws" -n "$prefix-x" -k none --memory 8
refuse "too little memory" 'opencode needs at least 512m' "$BIN" new "$T/ws" -n "$prefix-x" -k none --memory 100m
refuse "half a CPU" '--cpus must be a whole number of CPUs' "$BIN" new "$T/ws" -n "$prefix-x" -k none --cpus 0.5
OPENCODE_SANDBOX_CPUS=many refuse "limits in the environment that can't be read" 'OPENCODE_SANDBOX_CPUS must be a whole number' "$BIN" new "$T/ws" -n "$prefix-x" -k none

echo "== delete"
out="$("$BIN" rm "$prefix-a" "$prefix-b" "$prefix-nope" 2>&1)"
grep -q "removed $prefix-a and its disposable key SHA256" <<<"$out" && grep -q "no sandbox named '$prefix-nope'" <<<"$out" \
  && ok "rm" || bad "rm" "$out"
[[ ! -e "$DATA/keys/$prefix-a" ]] && ok "disposable key deleted" || bad "disposable key deleted"
refuse "rm --all needs -y without a terminal" 'add -y' "$BIN" rm --all
if (( ALL )); then
  check "rm --all -y" "removed $prefix-c" "$BIN" rm --all -y
  check "ls empty again" 'no sandboxes' "$BIN" ls
else
  skip "rm --all -y"
  remaining=()
  while IFS= read -r name; do remaining+=("$name"); done < <(owned_names)
  if (( ${#remaining[@]} )); then
    check "rm the rest by name" "removed $prefix-c" "$BIN" rm "${remaining[@]}"
  else
    bad "no test sandboxes found to remove"
  fi
  none "ls has none of the test's again"
fi

echo "== $pass passed, $fail failed"
(( fail == 0 ))
