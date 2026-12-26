#!/bin/bash
# Checks the local stack with its Tika server on a Linux machine.
#
# It runs the commands of the guide as they stand in docs/deployment.md, reads one
# scan, and checks what the guide says about the network and the endpoints of Tika.
# A small program on the machine stands in for the embedding model. The script stops
# at the first step that fails. Everything it starts is removed at its end. It does not
# run on a machine that has a local stack already, and never deletes a stack that it did
# not start.
#
# Usage: .github/scripts/tika-stack-check.sh [--commands [GUIDE]]
#   --commands  print the commands that the check takes from the guide and run nothing
set -euo pipefail

cd "$(dirname "$0")/../.."
guide=docs/deployment.md
guide_section='Tika in the local stack'

# section KIND prints the lines of the sh blocks (code) or the text (prose) under the heading of the guide.
section() {
  awk -v heading="#### $guide_section" -v kind="$1" '
    $0 == heading { on = 1; next }
    !code && /^#+ / { on = 0 }
    /^ *```/ { code = !code; next }
    on && (kind == "code") == code { sub(/^ +/, ""); print }
  ' "$guide"
}

if [ "${1:-}" = "--commands" ]; then
  guide=${2:-$guide}
  section code
  exit 0
fi

commands=()
while IFS= read -r line; do commands+=("$line"); done < <(section code)
[ "${#commands[@]}" -eq 2 ] || { echo "the guide has ${#commands[@]} commands for Tika, expected 2" >&2; exit 1; }
start_command=${commands[0]}
version_command=${commands[1]}
expected_version=$(section prose | grep -o 'Apache Tika [0-9][0-9.]*[0-9]' | head -1)

# The check deletes the stack at its end, and the name of the stack is the same in every
# directory. So it stops before it does anything when the machine has one already.
unset COMPOSE_PROJECT_NAME
earlier=$(docker volume ls -q -f name=quarry-local)
[ -z "$earlier" ] || { echo "the machine has an earlier stack, and this check would delete it: $earlier" >&2; exit 1; }

env_file=.env.local
# started is set directly before the first command that can start the stack.
started=
[ ! -e "$env_file" ] || { echo "$env_file exists, and this check would replace it" >&2; exit 1; }
work=$(mktemp -d)
stack=(docker compose -f docker-compose.local.yml -f docker-compose.tika.yml --env-file "$env_file")
servers=()

note() { echo "== $* (${SECONDS} s)"; }
fail() { echo "FAILED: $*" >&2; exit 1; }

cleanup() {
  local status=$?
  if [ "$status" -ne 0 ]; then "${stack[@]}" logs --no-color --tail 60 2>&1 || true; fi
  for server in ${servers[@]+"${servers[@]}"}; do kill "$server" 2>/dev/null || true; done
  if [ -n "$started" ]; then "${stack[@]}" down -v >/dev/null 2>&1 || true; fi
  rm -rf "$work" "$env_file"
  exit "$status"
}
trap cleanup EXIT

# A failed download is mostly the network or a registry, not the change.
download() { # NAME COMMAND...
  local name=$1
  shift
  for _ in 1 2 3; do
    if "$@" > "$work/download.log" 2>&1; then note "$name"; return 0; fi
    sleep 5
  done
  tail -20 "$work/download.log"
  echo "::error::$name failed three times. This is the network or a registry, not the change: run the job again."
  exit 1
}

docker version --format 'Docker {{.Server.Version}}'
docker compose version

# --- A scan: two pages of text, drawn as pictures -------------------------------
download 'program that draws the pages' sudo apt-get install -y --no-install-recommends poppler-utils fonts-dejavu-core
cat > "$work/pdf.py" <<'PY'
import sys, zlib

def pdf(pages, objects):
    """Joins the objects of each page to a file. objects gives the content and the resources of a page."""
    out, bodies, kids = b"%PDF-1.4\n", [None, None], []
    for page in pages:
        content, name, resource = objects(page)
        bodies.append(resource)
        bodies.append(b"<</Length %d>>stream\n%s\nendstream" % (len(content), content))
        bodies.append(b"<</Type/Page/Parent 2 0 R/MediaBox[0 0 595 842]/Contents %d 0 R/Resources<<%s %d 0 R>>>>>>" % (len(bodies), name, len(bodies) - 1))
        kids.append(b"%d 0 R" % len(bodies))
    bodies[0] = b"<</Type/Catalog/Pages 2 0 R>>"
    bodies[1] = b"<</Type/Pages/Count %d/Kids[%s]>>" % (len(kids), b" ".join(kids))
    offsets = []
    for number, body in enumerate(bodies, 1):
        offsets.append(len(out))
        out += b"%d 0 obj\n%s\nendobj\n" % (number, body)
    start = len(out)
    out += b"xref\n0 %d\n0000000000 65535 f \n" % (len(bodies) + 1) + b"".join(b"%010d 00000 n \n" % o for o in offsets)
    return out + b"trailer<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n" % (len(bodies) + 1, start)

def text(lines):
    content = b"BT /F 16 Tf 60 760 Td 30 TL " + b" ".join(b"(%s) Tj T*" % line.encode() for line in lines) + b" ET"
    return content, b"/Font<</F", b"<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>"

def picture(path):
    kind, size, _, pixels = open(path, "rb").read().split(b"\n", 3)
    assert kind == b"P5"
    width, height = map(int, size.split())
    data = zlib.compress(pixels)
    head = b"<</Type/XObject/Subtype/Image/Width %d/Height %d/ColorSpace/DeviceGray/BitsPerComponent 8/Filter/FlateDecode/Length %d>>" % (width, height, len(data))
    return b"q 595 0 0 842 0 0 cm /F Do Q", b"/XObject<</F", head + b"stream\n" + data + b"\nendstream"

target, kind, rest = sys.argv[1], sys.argv[2], sys.argv[3:]
open(target, "wb").write(pdf([page.split("|") for page in rest], text) if kind == "text" else pdf(rest, picture))
PY
python3 "$work/pdf.py" "$work/drawn.pdf" text \
  'Agreement about the delivery of paper|The supplier delivers within fourteen days.' \
  'Second page of the agreement|The notice period is three months.'
pdftoppm -gray -r 150 "$work/drawn.pdf" "$work/page"
python3 "$work/pdf.py" "$work/scan.pdf" picture "$work"/page-*.pgm
[ -z "$(pdftotext "$work/scan.pdf" - | tr -d '[:space:]')" ] || fail 'the scan has text of its own'
note 'scan drawn'

# --- The stand-in for the embedding model, and a program only for the machine itself
cat > "$work/model.py" <<'PY'
import http.server, json

class Model(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        asked = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        texts = asked["input"] if isinstance(asked["input"], list) else [asked["input"]]
        vectors = [{"index": i, "object": "embedding", "embedding": [1.0 + len(t) % 7] + [0.5] * 1023} for i, t in enumerate(texts)]
        body = json.dumps({"object": "list", "model": asked["model"], "data": vectors, "usage": {"prompt_tokens": 1, "total_tokens": 1}}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

http.server.ThreadingHTTPServer(("0.0.0.0", 18090), Model).serve_forever()
PY
python3 "$work/model.py" > "$work/model.log" 2>&1 &
servers+=($!)
python3 -m http.server 18091 --bind 127.0.0.1 --directory "$work" > /dev/null 2>&1 &
servers+=($!)

# --- The commands of the guide --------------------------------------------------
token=$(openssl rand -hex 32)
(umask 077; printf 'QUARRY_POSTGRES_PASSWORD=%s\nQUARRY_SERVICE_TOKEN=%s\nQUARRY_FAKE_MODE=false\nQUARRY_OPENAI_BASE_URL=http://host.docker.internal:18090/v1\nQUARRY_OPENAI_CHAT_MODEL=stand-in\nQUARRY_OPENAI_EMBEDDING_MODEL=stand-in\n' "$(openssl rand -hex 24)" "$token" > "$env_file")
download 'download of the images' "${stack[@]}" pull db tika
download 'build of the service' "${stack[@]}" build app
echo "$start_command"
started=1
eval "$start_command"
note 'stack started'
version() { eval "$version_command" 2>/dev/null; }
answers() { for _ in $(seq 1 30); do [ "$(version)" = "$expected_version" ] && return 0; sleep 1; done; return 1; }
echo "$version_command"
answers || fail "Tika does not print $expected_version, but: $(version)"
note "$expected_version answers the service"

# --- One scan --------------------------------------------------------------------
app=$("${stack[@]}" ps -q app)
db=$("${stack[@]}" ps -q db)
tika=$("${stack[@]}" ps -q tika)
query() { docker exec "$db" psql -U rag -d rag -Atc "$1"; }
curl -sSf -H "X-Service-Token: $token" -F "file=@$work/scan.pdf" -F doc_type=contract http://127.0.0.1:8081/ingest
echo
for _ in $(seq 1 90); do [ "$(query 'SELECT status FROM documents')" = processing ] || break; sleep 1; done
query "SELECT status,text_source,last_error,content FROM documents"
[ "$(query "SELECT status||' '||text_source FROM documents")" = 'completed ocr' ] || fail 'the scan was not read'
[ "$(query "SELECT split_part(content,chr(12),1) ~* 'delivers within fourteen days' AND split_part(content,chr(12),2) ~* 'notice period is three months' FROM documents")" = t ] ||
  fail 'the text of the two pages is not right'
[ "$(query 'SELECT count(*) FROM waiting_scans')" = 0 ] || fail 'the file of the scan is still in the database'
note 'scan read'

# --- What the container of Tika reaches ------------------------------------------
# A second container in the same network namespace has the tools that the image of Tika lacks.
tools=$(docker inspect "$db" --format '{{.Config.Image}}')
reaches() { docker run --rm --network "container:$1" --entrypoint timeout "$tools" 5 bash -c ">/dev/tcp/$2/$3" 2>/dev/null; }
address_of() { docker inspect "$1" --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}'; }
db_address=$(address_of "$db")
reaches "$app" 1.1.1.1 443 || fail 'the service does not reach the internet either: the method shows nothing'
reaches "$app" "$db_address" 5432 || fail 'the service does not reach the database either: the method shows nothing'
if reaches "$tika" 1.1.1.1 443; then fail 'Tika reaches the internet'; fi
if reaches "$tika" "$db_address" 5432 || reaches "$tika" db 5432; then fail 'Tika reaches the database'; fi
echo 'Tika reaches neither the internet nor the database'
gateway=$(docker network inspect quarry-local_tika --format '{{(index .IPAM.Config 0).Gateway}}')
reaches "$tika" "$gateway" 18090 || fail 'the guide says that Tika reaches programs of the machine that listen on every address'
for port in 18091 8081; do
  if reaches "$tika" "$gateway" "$port"; then fail "Tika reaches port $port, which listens only on 127.0.0.1"; fi
done
echo 'of the machine, Tika reaches a program on every address and none on 127.0.0.1'
[ -z "$(docker port "$tika")" ] || fail 'Tika publishes a port'
note 'network checked'

# --- What answers ------------------------------------------------------------------
tika_address=$(address_of "$tika")
status_of() { curl -s -o /dev/null -m 10 -w '%{http_code}' "http://$tika_address:9998/$1"; }
for path in tika version; do [ "$(status_of "$path")" = 200 ] || fail "/$path does not answer"; done
for path in async config detect/stream language/string meta pipes rmeta status translate unpack; do
  code=$(status_of "$path")
  [ "$code" = 404 ] || fail "/$path answers with $code"
done
echo 'only /tika and /version answer'

docker exec "$tika" sh -c 'kill 1'
restarts() { docker inspect "$tika" --format '{{.RestartCount}}'; }
# The old process can still answer for a moment, so the count comes first.
for _ in $(seq 1 30); do [ "$(restarts)" -eq 0 ] || break; sleep 1; done
[ "$(restarts)" -ge 1 ] || fail 'Docker did not start Tika again'
answers || fail 'Tika did not come back after its end'
note 'Tika was started again after its end'
