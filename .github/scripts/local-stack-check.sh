#!/bin/bash
# Checks the local stack with its model server on a Linux machine.
#
# It builds the image and runs the commands of the Quick Start in README.md as they
# stand, in an empty directory, with that image in place of the published one, from
# the Compose file of the image to an answer that cites the text. It then checks
# what the network outside can reach, a model server on the same host, that the
# README costs an earlier stack no document, and a published image, with commands of
# docs/deployment.md. It prints the times, the
# memory and the disk used, and stops at the first step that fails. Everything it
# starts is removed at its end. It does not run on a machine that has a local stack
# already, and never deletes a stack that it did not start.
#
# Usage: .github/scripts/local-stack-check.sh [--list | --commands [GUIDE [README]]]
#   --list      print the commands of the README up to the first answer and run nothing
#   --commands  print everything the check takes from the README and the guide and run nothing
set -euo pipefail

cd "$(dirname "$0")/../.."
root=$PWD
guide=$root/docs/deployment.md
readme=$root/README.md
compose=docker-compose.local.yml
# The sections of the README that make the start, in the order of the commands.
readme_sections=('### Look for an earlier stack' '### Get the files' '### Write the settings' '### Start on Linux' '### Check the setup' '### Send a document and ask')
host_section='#### Ollama on the Linux host'
clean_section='#### Stop and clean up'
password_section='### If something fails'
min_commands=8
max_commands=16
# The tag that the image gets in the job, in place of the published one.
built_image=quarry-rag:ci

# section FILE HEADING prints the lines of the sh blocks under a heading, as it is
# written with its hashes, up to the next heading.
section() {
  awk -v heading="$2" '
    $0 == heading { on = 1; next }
    !code && /^#+ / { on = 0 }
    on && /^```sh$/ { code = 1; next }
    on && /^```$/ { code = 0; next }
    on && code { print }
  ' "$1"
}

# The commands of the README from the empty directory to the first answer.
readme_commands() {
  local heading
  for heading in "${readme_sections[@]}"; do section "$readme" "$heading"; done
}

# The line for a second stack stands in a list, so its block is indented.
second_stack_command() { sed -n "s/^ *\(printf 'COMPOSE_PROJECT_NAME=.*\)$/\1/p" "$readme"; }

if [ "${1:-}" = "--commands" ]; then
  guide=${2:-$guide}
  readme=${3:-$readme}
  # A release changes the version in the README before the image of that version is
  # published, so the version alone is no reason to run the check.
  readme_commands | sed -E 's/^(image=[^:]+:)[0-9]+\.[0-9]+\.[0-9]+$/\1<version>/'
  second_stack_command
  section "$readme" "$password_section"
  for name in "$host_section" "$clean_section"; do section "$guide" "$name"; done
  exit 0
fi

guide_commands=()
while IFS= read -r line; do guide_commands+=("$line"); done < <(readme_commands)
if [ "${#guide_commands[@]}" -lt "$min_commands" ] || [ "${#guide_commands[@]}" -gt "$max_commands" ]; then
  echo "the README has ${#guide_commands[@]} commands from the empty directory to an answer, expected $min_commands to $max_commands" >&2
  exit 1
fi
if [ "${1:-}" = "--list" ]; then
  printf '%s\n' "${guide_commands[@]}"
  exit 0
fi

# The check deletes the stack at its end, and the name of the stack is the same in every
# directory. So it stops before it does anything when the machine has one already.
unset COMPOSE_PROJECT_NAME
earlier=$(docker volume ls -q -f name=quarry-local -f name=quarry-demo)
[ -z "$earlier" ] || { echo "the machine has an earlier stack, and this check would delete it: $earlier" >&2; exit 1; }

env_file=.env.local
# started is set directly before the first command that can start the stack.
started=
work=
stack_dir=
log_dir=$(mktemp -d)
# What the commands print is kept apart from log_dir, which a server of the job lists.
out_dir=$(mktemp -d)
samples=$log_dir/samples
sampler=
image_dir=
second_dir=
declare -A seconds=()

note() { echo "== $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }

timed() { # NAME COMMAND... : run, store the seconds under NAME
  local name=$1 start=$SECONDS
  shift
  "$@"
  seconds[$name]=$((SECONDS - start))
  note "$name: ${seconds[$name]} s"
}

# A failed download is mostly the network or a registry, not the change.
download() { # NAME COMMAND... : like timed, with three attempts
  local name=$1 start=$SECONDS
  shift
  for _ in 1 2 3; do
    if "$@"; then
      seconds[$name]=$((SECONDS - start))
      note "$name: ${seconds[$name]} s"
      return 0
    fi
    sleep 10
  done
  echo "::error::$name failed three times. This is the network or a registry, not the change: run the job again."
  exit 1
}

# A network of its own stands in for another computer, with this machine as its
# route to every address.
outside_address=198.51.100.1
outside_add() {
  sudo ip netns add outside
  sudo ip link add outside0 type veth peer name outside1
  sudo ip link set outside1 netns outside
  sudo ip addr add "$outside_address/30" dev outside0
  sudo ip link set outside0 up
  sudo ip netns exec outside ip addr add 198.51.100.2/30 dev outside1
  sudo ip netns exec outside ip link set outside1 up
  sudo ip netns exec outside ip route add default via "$outside_address"
}
outside_reaches() { sudo ip netns exec outside timeout 3 bash -c ">/dev/tcp/$1/$2" 2>/dev/null; }
address_of() { docker inspect "$1" --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}'; }

cleanup() {
  local status=$?
  [ -n "$sampler" ] && kill "$sampler" 2>/dev/null || true
  cd "${stack_dir:-$root}"
  if [ "$status" -ne 0 ]; then
    tail -20 "$log_dir/curl.err" 2>/dev/null || true
    docker compose -f "$compose" --env-file "$env_file" --profile models logs --no-color --tail 80 2>&1 || true
    [ -f "$second_dir/$env_file" ] && docker compose -f "$second_dir/$compose" --env-file "$second_dir/$env_file" --profile models logs --no-color --tail 80 2>&1 || true
  fi
  sudo ip netns del outside 2>/dev/null || true
  if [ -n "$started" ]; then remove_stacks; fi
  docker rmi "$built_image" >/dev/null 2>&1 || true
  cd "$root"
  rm -rf "$log_dir" "$out_dir" "$image_dir" "$work"
  exit "$status"
}
trap cleanup EXIT

# remove_stacks deletes the containers and the volumes of the stacks that the check started.
remove_stacks() {
  docker rm -f hostollama imageuser >/dev/null 2>&1 || true
  [ -f "$second_dir/$env_file" ] && docker compose -f "$second_dir/$compose" --env-file "$second_dir/$env_file" --profile models down -v >/dev/null 2>&1 || true
  [ -n "$image_dir" ] && docker compose -f "$image_dir/$compose" --env-file "$image_dir/$env_file" --profile models down -v >/dev/null 2>&1 || true
  docker compose -f "$compose" --env-file "$env_file" --profile models down -v >/dev/null 2>&1 || true
}

# Memory of every container and of the machine, in MiB, every few seconds.
sample() {
  while true; do
    now=$(date +%s)
    docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' 2>/dev/null | awk -v t="$now" '
      { v = $2; n = v + 0
        if (v ~ /GiB/) n *= 1024; else if (v ~ /KiB/) n /= 1024; else if (v ~ /GB/) n *= 953.67; else if (v ~ /MB/) n *= 0.9537
        printf "C %s %s %.0f\n", t, $1, n }' >> "$samples" || true
    free -m | awk -v t="$now" 'NR == 2 { printf "H %s used %s\n", t, $3 }' >> "$samples"
    sleep 3
  done
}

peaks() {
  awk '
    $1 == "H" { if ($4 > host) host = $4 }
    $1 == "C" { sum[$2] += $4; if ($4 > one[$3]) one[$3] = $4 }
    END {
      for (t in sum) if (sum[t] > total) total = sum[t]
      printf "machine %d\ncontainers %d\n", host, total
      for (n in one) printf "container %s %d\n", n, one[n]
    }' "$samples"
}

disk_used() { df -m --output=used / | tail -1 | tr -d ' '; }

wait_for_document() { # COMMAND : repeat the list command until no document is processing
  local out start=$SECONDS
  for _ in $(seq 1 120); do
    out=$(eval "$1" 2>> "$log_dir/curl.err")
    case $out in
      *'"status": "failed"'* | *'"status":"failed"'*) echo "$out"; fail 'the document failed' ;;
      *'"status": "processing"'* | *'"status":"processing"'*) sleep 5 ;;
      *) break ;;
    esac
  done
  case $out in *completed*) ;; *) echo "$out"; fail 'the document did not complete' ;; esac
  seconds['wait for the document']=$((SECONDS - start))
}

check_answer() { # JSON : the answer cites the text
  printf '%s' "$1" | jq -e '(.answer | length > 0) and (.scored_chunks | length >= 1) and (.citations | length >= 1)' >/dev/null ||
    { printf '%s\n' "$1" | head -c 3000; fail 'the answer does not cite the uploaded text'; }
}

note "machine: $(nproc) CPUs, $(free -m | awk 'NR == 2 { print $2 }') MiB memory, $(df -m --output=avail / | tail -1 | tr -d ' ') MiB disk free"
memory_base=$(free -m | awk 'NR == 2 { print $3 }')

# --- Warm-up: images and the build, timed apart from the start ----------------
docker version --format 'Docker {{.Server.Version}}'
docker compose version
note 'warm-up: images and build'
warm_env=$(mktemp)
printf 'QUARRY_POSTGRES_PASSWORD=x\nQUARRY_SERVICE_TOKEN=x\n' > "$warm_env"
warm=(docker compose -f "$compose" --env-file "$warm_env" --profile models)
disk_before=$(disk_used)
download 'download of the images' "${warm[@]}" pull db ollama
# The image that the README names is the one of this checkout, built as the guide builds it.
download 'build of the service' docker build --target runtime -t "$built_image" "$root"
rm -f "$warm_env"

: > "$samples"
sample &
sampler=$!

# --- The commands of the README, as they stand there, in an empty directory ------
work=$(mktemp -d)
cd "$work"
[ -z "$(find . -mindepth 1 -maxdepth 1)" ] || fail 'the directory is not empty'
note "README: ${#guide_commands[@]} commands"
all_output=$out_dir/all
: > "$all_output"
named_image=
answer=
for command in "${guide_commands[@]}"; do
  note "$command" | cut -c1-120
  case $command in
    'docker volume ls '*)
      earlier=$(eval "$command")
      [ -z "$earlier" ] || fail "the machine has an earlier stack: $earlier" ;;
    image=ghcr.io/victoroide/quarry-rag:[0-9]*)
      # The job runs the image that it built, in place of the published one.
      named_image=${command#image=}
      eval "image=$built_image" ;;
    *' up '*)
      started=1
      start=$SECONDS
      eval "$command" 2>&1 | tee -a "$all_output" || {
        echo '::error::The stack did not start. If the log of ollama-pull shows a failed download, run the job again.'
        exit 1
      }
      job=$(docker compose -f "$compose" --env-file "$env_file" --profile models ps -aq ollama-pull)
      read -r job_start job_end <<< "$(docker inspect "$job" --format '{{.State.StartedAt}} {{.State.FinishedAt}}')"
      download_seconds=$(($(date -d "$job_end" +%s) - $(date -d "$job_start" +%s)))
      seconds['download of the models']=$download_seconds
      seconds['start of the stack']=$((SECONDS - start - download_seconds))
      note "download of the models: $download_seconds s, start of the stack: ${seconds['start of the stack']} s" ;;
    *'/app/server check')
      status=0
      out=$(eval "$command" 2>&1) || status=$?
      printf '%s\n' "$out" | tee -a "$all_output"
      [ "$status" -eq 0 ] || fail "the check of a healthy stack ended with $status"
      ! grep -q '^FAILED' <<< "$out" || fail 'the check of a healthy stack has a FAILED line' ;;
    curl*'/documents'*)
      wait_for_document "$command" ;;
    curl*'/query'*)
      question=$command
      start=$SECONDS
      answer=$(eval "$command" 2>> "$log_dir/curl.err")
      seconds['first answer']=$((SECONDS - start))
      check_answer "$answer" ;;
    curl*)
      eval "$command" > /dev/null 2>> "$log_dir/curl.err" ;;
    *)
      eval "$command" >> "$all_output" 2>&1 || { cat "$all_output"; fail "the command failed: $command"; } ;;
  esac
  if [[ $command == mkdir* ]]; then
    stack_dir=$PWD
  fi
done
[ -n "$named_image" ] || fail 'the README names no published image'
[ -n "$answer" ] || fail 'the README has no command that asks a question'
printf '%s\n' "$answer" | jq -r '"answer: \(.answer)"'
note "first answer: ${seconds['first answer']} s"

# --- What the commands left behind ----------------------------------------------
note 'files and secrets'
stack_dir=$PWD
held=$(find . -mindepth 1 -maxdepth 1 -printf '%f\n' | LC_ALL=C sort | tr '\n' ' ')
[ "$held" = '.env.local docker-compose.local.yml ' ] || fail "the directory holds $held, not the Compose file and .env.local"
[ "$(stat -c %a "$env_file")" = 600 ] || fail '.env.local is readable by others'
cmp "$root/$compose" "$compose" || fail 'the Compose file of the image differs from the repository'
for file in docker-compose.tika.yml docker-compose.tika.json; do
  docker run --rm --entrypoint cat "$built_image" "/usr/share/quarry-rag/$file" | cmp - "$root/$file" || fail "$file of the image differs from the repository"
done
for name in QUARRY_POSTGRES_PASSWORD QUARRY_SERVICE_TOKEN; do
  value=$(sed -n "s/^$name=//p" "$env_file")
  [ "${#value}" -ge 48 ] || fail "$name is too short"
  [[ $value =~ ^[0-9a-f]+$ ]] || fail "$name is not made of hexadecimal digits"
  if grep -rqF "$value" "$out_dir" "$log_dir"; then fail "what the commands printed holds $name"; fi
done
[ "$(sed -n 's/^QUARRY_POSTGRES_PASSWORD=//p' "$env_file")" != "$(sed -n 's/^QUARRY_SERVICE_TOKEN=//p' "$env_file")" ] || fail 'the two secrets are equal'

# --- The model server keeps its models loaded ------------------------------------
chat_model=$(sed -n 's/^QUARRY_OPENAI_CHAT_MODEL=//p' "$env_file")
embedding_model=$(sed -n 's/^QUARRY_OPENAI_EMBEDDING_MODEL=//p' "$env_file")
loaded=$(docker compose -f "$compose" --env-file "$env_file" --profile models exec -T ollama ollama ps)
printf '%s\n' "$loaded"
for model in "$chat_model" "$embedding_model"; do
  grep -q "^$model .*Forever[[:space:]]*$" <<< "$loaded" || fail "ollama does not list $model as loaded without an end time"
done

start=$SECONDS
answer=$(eval "$question" 2>> "$log_dir/curl.err")
seconds['second answer']=$((SECONDS - start))
check_answer "$answer"
note "second answer, models loaded: ${seconds['second answer']} s"

# --- The check of the setup with a wrong chat model -------------------------------
note 'server check with a wrong chat model'
stack=(docker compose -f "$compose" --env-file "$env_file" --profile models exec -T)
# -e sets the name only for this run of the check. The service keeps its own.
status=0
out=$("${stack[@]}" -e OPENAI_CHAT_MODEL=absent:1b app /app/server check 2>&1) || status=$?
printf '%s\n' "$out"
[ "$status" -eq 1 ] || fail "the check with a wrong chat model ended with $status, expected 1"
grep -q '^FAILED   chat       the server does not know the model absent:1b' <<< "$out" || fail 'the check did not name the wrong chat model'
[ "$(grep -c '^FAILED' <<< "$out")" -eq 1 ] || fail 'the check with a wrong chat model has another FAILED line'
sleep 4
disk_after=$(disk_used)
volume_mb=$(docker compose -f "$compose" --env-file "$env_file" --profile models exec -T ollama du -sm /root/.ollama | cut -f1)

# --- What the network outside can reach --------------------------------------
note 'exposure'
app=$(docker compose -f "$compose" --env-file "$env_file" ps -q app)
db=$(docker compose -f "$compose" --env-file "$env_file" ps -q db)
model=$(docker compose -f "$compose" --env-file "$env_file" --profile models ps -q ollama)
[ "$(docker port "$app")" = '8081/tcp -> 127.0.0.1:8081' ] || fail 'the service must publish only 127.0.0.1:8081'
[ -z "$(docker port "$db")" ] || fail 'the database publishes a port'
[ -z "$(docker port "$model")" ] || fail 'the model server publishes a port'
if ss -H -ltn | grep -E ':(11434|5432)[[:space:]]'; then fail 'the machine listens on the port of the database or of the model server'; fi
sudo iptables -t nat -S DOCKER | grep -- '--dport' || true
if sudo iptables -t nat -S DOCKER | grep -E -- '--dport (11434|5432)'; then fail 'Docker forwards the port of the database or of the model server'; fi
host_ip=$(ip -4 route get 1.1.1.1 | awk '{ for (i = 1; i <= NF; i++) if ($i == "src") { print $(i + 1); exit } }')
reaches() { timeout 3 bash -c ">/dev/tcp/$1/$2" 2>/dev/null; }
python3 -m http.server 18080 --bind 0.0.0.0 --directory "$log_dir" > /dev/null 2>&1 &
control=$!
for _ in $(seq 1 20); do reaches "$host_ip" 18080 && break; sleep 0.5; done
reaches "$host_ip" 18080 || fail "a server on every address is not reachable at $host_ip: the method shows nothing"
outside_add
outside_reaches "$outside_address" 18080 || fail 'the second network does not reach the machine: the method shows nothing'
kill "$control"
for port in 11434 5432 8081; do
  if reaches "$host_ip" "$port"; then fail "port $port is reachable at $host_ip"; fi
  if outside_reaches "$outside_address" "$port"; then fail "port $port is reachable from another network"; fi
  echo "port $port is not reachable at $host_ip, nor from another network"
done
if outside_reaches "$(address_of "$model")" 11434; then fail 'another network reaches the container of the model server'; fi
if outside_reaches "$(address_of "$db")" 5432; then fail 'another network reaches the container of the database'; fi
reaches "$(address_of "$model")" 11434 || fail 'the guide says that the machine itself reaches the container of the model server'
reaches 127.0.0.1 8081 || fail 'the service is not reachable on 127.0.0.1'

# --- A later start needs no download ------------------------------------------
note 'later start'
docker compose -f "$compose" --env-file "$env_file" --profile models down
start_command=$(printf '%s\n' "${guide_commands[@]}" | grep -m1 ' up ')
later_command=${start_command/ --build/}
timed 'later start of the stack' eval "$later_command"
if docker compose -f "$compose" --env-file "$env_file" --profile models logs ollama-pull | grep -qi 'pulling'; then
  fail 'a later start downloaded a model again'
fi

# --- The job that downloads the models, without a network -----------------------
note 'the download job without a network'
model_image=$(docker compose -f "$compose" --env-file "$env_file" --profile models config --images ollama-pull)
job_script=$(docker compose -f "$compose" --env-file "$env_file" --profile models config --format json | jq -r '.services["ollama-pull"].command[0]' | sed 's/\$\$/$/g')
offline_job() { timeout 90 docker run --rm --network none --entrypoint /bin/sh "$@" "$model_image" -ec "$job_script"; }
offline_job -v quarry-local_ollama:/root/.ollama || fail 'with both models in the volume the job needs a network'
status=0
offline_job || status=$?
if [ "$status" -eq 0 ] || [ "$status" -eq 124 ]; then fail "a failed download must end the job with an error, got $status"; fi

# --- Ollama on the same host --------------------------------------------------
note 'ollama on the host'
host_commands=()
while IFS= read -r line; do host_commands+=("$line"); done < <(section "$guide" "$host_section")
bridge_command=$(printf '%s\n' "${host_commands[@]}" | grep -m1 '^BRIDGE=')
serve_command=$(printf '%s\n' "${host_commands[@]}" | grep -m1 'ollama serve')
check_command=$(printf '%s\n' "${host_commands[@]}" | grep -m1 '^ss ')
[ -n "$bridge_command" ] && [ -n "$serve_command" ] && [ -n "$check_command" ] || fail 'the guide lacks a command of the part about Ollama on the host'
# A container on the network of the machine stands in for the ollama program.
ollama() { docker run --rm --network host --name hostollama -e "OLLAMA_HOST=$OLLAMA_HOST" -e "OLLAMA_CONTEXT_LENGTH=$OLLAMA_CONTEXT_LENGTH" "$model_image" "$@"; }
eval "$bridge_command"
docker_gateway=$BRIDGE
listens() { for _ in $(seq 1 30); do ss -H -ltn 'sport = :11434' | grep -q . && return 0; sleep 1; done; return 1; }
from_container() { docker compose -f "$compose" --env-file "$env_file" exec -T app wget -T 5 -qO- http://host.docker.internal:11434/api/version; }
# Without an address Ollama would listen on every address: the command must stop.
note 'ollama without an address'
if (BRIDGE=''; eval "$serve_command") > "$log_dir/ollama-empty.log" 2>&1; then fail 'the guide started ollama without an address'; fi
grep -q 'is empty' "$log_dir/ollama-empty.log" || { cat "$log_dir/ollama-empty.log"; fail 'the guide gives no message when the address is empty'; }
[ -z "$(docker ps -q --filter name=hostollama)" ] || fail 'ollama started without an address'
cat "$log_dir/ollama-empty.log"

for bind in bridge loopback all; do
  case $bind in
    bridge) BRIDGE=$docker_gateway ;;
    loopback) BRIDGE=127.0.0.1 ;;
    all) BRIDGE=0.0.0.0 ;;
  esac
  note "ollama listens on $BRIDGE"
  (eval "$serve_command") > "$log_dir/ollama-$bind.log" 2>&1 &
  server=$!
  listens || { cat "$log_dir/ollama-$bind.log"; fail 'ollama did not start'; }
  eval "$check_command" | tee "$log_dir/ss-$bind"
  case $bind in
    bridge)
      grep -q "$docker_gateway:11434" "$log_dir/ss-$bind" || fail 'the check does not show the bridge address'
      from_container | grep -q version || fail 'the service cannot reach ollama on the bridge address'
      if reaches "$host_ip" 11434; then fail 'ollama on the bridge address is reachable at the address of the machine'; fi
      echo "ollama on the bridge address: reached from the container, not at $host_ip"
      docker run --rm --entrypoint wget "$built_image" -T 5 -qO- "http://$docker_gateway:11434/api/version" ||
        fail 'the guide says that every container reaches ollama on the bridge address'
      if outside_reaches "$docker_gateway" 11434; then echo 'a computer with a route to the bridge address reaches it'; else echo 'a computer with a route to the bridge address does not reach it'; fi
      sudo iptables -I INPUT -p tcp --dport 11434 -j DROP
      if from_container; then fail 'the guide says that a firewall stops the service too'; fi
      sudo iptables -I INPUT -s 172.16.0.0/12 -d "$docker_gateway" -p tcp --dport 11434 -j ACCEPT
      from_container | grep -q version || fail 'a rule for the networks of Docker does not let the service through'
      if outside_reaches "$docker_gateway" 11434; then fail 'the firewall does not close the bridge address to another network'; fi
      sudo iptables -D INPUT -s 172.16.0.0/12 -d "$docker_gateway" -p tcp --dport 11434 -j ACCEPT
      sudo iptables -D INPUT -p tcp --dport 11434 -j DROP ;;
    loopback)
      if from_container; then fail 'a server on 127.0.0.1 was reached from the container'; fi
      echo 'ollama on 127.0.0.1: refused for the container, as the guide says' ;;
    all)
      reaches "$host_ip" 11434 && echo "ollama on every address: reachable at $host_ip" ;;
  esac
  docker stop hostollama > /dev/null
  wait "$server" 2>/dev/null || true
done

# --- The README costs an earlier stack no document -------------------------------
# The memory of a second stack does not belong to the numbers of one stack.
kill "$sampler" 2>/dev/null || true
sampler=
command_like() { printf '%s\n' "${guide_commands[@]}" | grep -m1 -- "$1"; }
list_command=$(command_like '/documents')
documents() { eval "$1" 2>> "$log_dir/curl.err" | jq -r '.documents[] | "\(.document_id) \(.status)"' | LC_ALL=C sort; }
kept=$(documents "$list_command")
[[ $kept == *completed* ]] || fail 'the first stack has no completed document, so the next steps show nothing'
still_there() { # WHEN : the first stack has the same documents and answers from them
  [ "$(documents "$list_command")" = "$kept" ] || fail "the first stack has other documents $1"
  check_answer "$(eval "$question" 2>> "$log_dir/curl.err")"
  note "the first stack has its document and answers $1"
}
settings_commands=()
while IFS= read -r line; do settings_commands+=("$line"); done < <(section "$readme" '### Write the settings')
second_command=$(second_stack_command)
[ -n "$second_command" ] || fail 'the README has no line for a second stack'
eval "$(command_like '^docker volume ls ')" | grep -x quarry-local_pgdata || fail 'the README does not find the volume of an earlier stack'

note 'the settings where .env.local exists'
cp -p "$env_file" "$out_dir/env.before"
(for command in "${settings_commands[@]}" "$second_command"; do eval "$command"; done) > "$out_dir/settings" 2>&1
cat "$out_dir/settings"
grep -q 'exists and stays as it is' "$out_dir/settings" || fail 'the README does not say that .env.local exists'
cmp "$out_dir/env.before" "$env_file" || fail 'the README changed a .env.local that exists'
[ "$(stat -c '%a %Y' "$out_dir/env.before")" = "$(stat -c '%a %Y' "$env_file")" ] || fail 'the README wrote to a .env.local that exists'

note 'a second stack'
second_dir=$work/quarry-demo
(
  cd "$work"
  for command in "${guide_commands[@]}"; do
    # The README names another directory, and the line of the second stack follows the settings.
    case $command in
      mkdir*) eval "${command//quarry/quarry-demo}" ;;
      image=*) eval "image=$built_image" ;;
      *' up '*) eval "$second_command"; eval "$command"; break ;;
      'docker volume ls '*) ;;
      *) eval "$command" ;;
    esac
  done
  [ "$PWD" = "$second_dir" ] || fail 'the second stack has no directory of its own'
  second_list=${list_command/localhost:8081/localhost:8082}
  eval "$second_list" 2>> "$log_dir/curl.err" | jq -e '.documents | length == 0' > /dev/null || fail 'the second stack does not start empty'
  ingest_command=$(command_like '/ingest')
  eval "${ingest_command/localhost:8081/localhost:8082}" > /dev/null 2>> "$log_dir/curl.err"
  wait_for_document "$second_list"
  second_kept=$(documents "$second_list")
  [ -n "$second_kept" ] && [ "$second_kept" != "$kept" ] || fail 'the second stack has no document of its own'
)
docker volume ls -q | grep -x quarry-demo_pgdata || fail 'the second stack has no volume of its own'
still_there 'beside a second stack'
docker compose -f "$second_dir/$compose" --env-file "$second_dir/$env_file" --profile models down -v
still_there 'after the second stack is gone'

note 'a new password in .env.local'
sed -i "s/^QUARRY_POSTGRES_PASSWORD=.*/QUARRY_POSTGRES_PASSWORD=$(hex 24)/" "$env_file"
if eval "$later_command --wait-timeout 120"; then fail 'the service started with a password that the database does not have'; fi
docker compose -f "$compose" --env-file "$env_file" logs --no-color app > "$out_dir/refused" 2>&1
grep -q 'SQLSTATE 28P01' "$out_dir/refused" || { tail -5 "$out_dir/refused"; fail 'the log does not show SQLSTATE 28P01'; }
password_commands=()
while IFS= read -r line; do password_commands+=("$line"); done < <(section "$readme" "$password_section")
[ "${#password_commands[@]}" -ge 1 ] || fail 'the README has no command for SQLSTATE 28P01'
for command in "${password_commands[@]}"; do
  note "$command" | cut -c1-120
  eval "$command" 2>&1 | tee -a "$out_dir/password"
done
eval "$later_command"
docker compose -f "$compose" --env-file "$env_file" logs --no-color >> "$out_dir/password" 2>&1
if grep -qF "$(sed -n 's/^QUARRY_POSTGRES_PASSWORD=//p' "$env_file")" "$out_dir/password"; then fail 'the commands or a log show the new password'; fi
still_there 'with the new password'

# --- A published image from a folder with two files ---------------------------
note 'published image'
# A new database, because the image can be older than the checkout. The models stay.
docker compose -f "$compose" --env-file "$env_file" --profile models down
docker volume rm quarry-local_pgdata > /dev/null
# The published image is the one that the README names. Its release can be older than the checkout.
image=$named_image
image_dir=$(mktemp -d)
cp "$compose" "$image_dir/"
{ grep -v '^QUARRY_IMAGE=' "$env_file" || true; echo "QUARRY_IMAGE=$image"; } > "$image_dir/$env_file"
[ "$(find "$image_dir" -type f | wc -l)" -eq 2 ] || fail 'the folder must hold two files'
image_run() { (cd "$image_dir" && eval "$1"); }
timed 'start with a published image' image_run "$later_command"
# The token is the one of the README, which the new database takes from the same file.
image_run "$(printf '%s\n' "${guide_commands[@]}" | grep -m1 '/ingest')" > /dev/null
wait_for_document "$(printf '%s\n' "${guide_commands[@]}" | grep -m1 '/documents')"
[ "$(docker compose -f "$image_dir/$compose" --env-file "$image_dir/$env_file" ps app --format '{{.Image}}')" = "$image" ] || fail 'the service does not run the published image'
image_info=$(docker image inspect "$image" --format '{{.Config.User}} {{.Size}}')
note "published image: user and size $image_info"
[ "${image_info%% *}" = 10001:10001 ] || fail 'the image does not run as 10001:10001'

# --- The clean-up of the guide, last, because it removes the Ollama image --------
note 'clean-up of the guide'
clean_commands=()
while IFS= read -r line; do clean_commands+=("$line"); done < <(section "$guide" "$clean_section" | grep '^docker ')
[ "${#clean_commands[@]}" -ge 2 ] || fail 'the guide lacks the clean-up commands'
for command in "${clean_commands[@]}"; do
  note "$command" | cut -c1-120
  if [[ $command == 'docker image rm '* ]]; then
    docker run -d --name imageuser --entrypoint sleep "$model_image" 600 > /dev/null
    if eval "$command"; then fail 'the clean-up removed an image that another container uses'; fi
    docker rm -f imageuser > /dev/null
  fi
  eval "$command"
done
if docker volume ls -q | grep -q '^quarry-local_'; then fail 'the clean-up left a volume'; fi
if docker image ls | grep -q '^ollama/ollama'; then fail 'the clean-up left the Ollama image'; fi
docker image ls --format '{{.Repository}}:{{.Tag}} {{.Size}}' | grep -E 'pgvector|quarry' || true

# --- Report ---------------------------------------------------------------------
{
  echo '### Local stack with its model server'
  echo
  echo '| Step | Seconds |'
  echo '|---|---|'
  for name in 'download of the images' 'download of the models' 'build of the service' 'start of the stack' \
    'wait for the document' 'first answer' 'second answer' 'later start of the stack' 'start with a published image'; do
    echo "| $name | ${seconds[$name]:-} |"
  done
  echo
  echo "Disk: ${disk_before} MB used before, $disk_after MB after, $((disk_after - disk_before)) MB more. Models in the volume: $volume_mb MB."
  echo
  echo "Memory in MiB, peak of the samples; the machine used $memory_base before the start:"
  echo
  echo '```'
  peaks
  echo '```'
  echo
  echo "Published image: $image, user and size in bytes: $image_info."
} | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
note 'all steps passed'
