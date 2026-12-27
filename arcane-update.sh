#!/usr/bin/env bash
# arcane-update.sh — find image updates across every Arcane environment, let you
# skip any, then apply the rest:
#
#   regular images  → pull → vuln scan. If the new image has fixable OS-package
#                      vulns: Copacetic patch → compose `image:` switched to
#                      "<ref>-patched" → project redeployed. Otherwise (or if the
#                      patch fails): `projects upgrade <project> <services…>`.
#                      Standalone containers → `containers update` (never patched).
#   *-patched images → pull upstream → vuln scan → Copacetic patch → redeploy.
#                      If the new upstream has nothing fixable, the compose file
#                      is switched back to the plain upstream tag. If the patch
#                      fails: (optionally) drop "-patched" and redeploy on upstream.
#
# Needs: arcane-cli >= 3.x (configured with server-url + api-key), jq >= 1.6, curl, gum
#
# Env overrides:
#   ARCANE_URL / ARCANE_API_KEY  (default: read from ~/.config/arcanecli.yml)
#   ARCANE_TOKEN                 (bearer token instead of API key)
#   ARCANE_AUTH_HEADER           (default: X-API-Key)
#   ARCANE_PATCH_SUFFIX          (default: patched)
#   SCAN_TIMEOUT / PATCH_TIMEOUT (seconds; default 1800 / 2700)
#   PATCH_SEVERITY               (same as --patch-severity)

set -uo pipefail

PATCH_SUFFIX="${ARCANE_PATCH_SUFFIX:-patched}"
CFG="${ARCANE_CLI_CONFIG:-$HOME/.config/arcanecli.yml}"
AUTH_HEADER="${ARCANE_AUTH_HEADER:-X-API-Key}"
SCAN_TIMEOUT="${SCAN_TIMEOUT:-1800}"
PATCH_TIMEOUT="${PATCH_TIMEOUT:-2700}"
POLL="${POLL_INTERVAL:-5}"
STATE_DIR="${XDG_STATE_HOME:-$HOME/.local/state}/arcane-update"

DRY_RUN=0 ASSUME_YES=0 REFRESH=1 FALLBACK=ask ONLY_ENV="" DEBUG_DIR="" AUTO_PATCH=1
PATCH_SEVERITY="${PATCH_SEVERITY:-}"

usage() {
  cat <<EOF
usage: ${0##*/} [options]

  -n, --dry-run        find updates and show the plan, change nothing
  -y, --yes            no prompts: update everything found, auto-fallback on failed patches
  -a, --agent NAME|ID  only this agent/environment (comma-separate for several)
      --no-refresh     use Arcane's cached update info instead of re-checking registries
      --no-fallback    never rewrite compose files when a patch fails
      --no-auto-patch  don't scan/patch regular images; always re-patch -patched ones
      --patch-severity LIST  only fixable vulns of these severities trigger a patch
                       (comma list of critical,high,medium,low,unknown; default: all)
      --debug DIR      save every raw API/CLI response into DIR (for troubleshooting)
  -h, --help
EOF
}

while (($#)); do
  case $1 in
    -n|--dry-run) DRY_RUN=1 ;;
    -y|--yes) ASSUME_YES=1 ;;
    -a|--agent|-e|--env) ONLY_ENV=${2:?}; shift ;;
    --no-refresh) REFRESH=0 ;;
    --no-fallback) FALLBACK=never ;;
    --no-auto-patch) AUTO_PATCH=0 ;;
    --patch-severity) PATCH_SEVERITY=${2:?}; shift ;;
    --debug) DEBUG_DIR=${2:?}; mkdir -p "$DEBUG_DIR"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 1 ;;
  esac
  shift
done

die()  { gum style --foreground 196 "✗ $*" >&2; exit 1; }
info() { gum style --foreground 245 "$*" >&2; }
warn() { gum style --foreground 214 "! $*" >&2; }

# The binary is "arcane" from go install, "arcane-cli" from the AUR. Override with ARCANE_CLI=…
if [[ -z ${ARCANE_CLI:-} ]]; then
  for c in arcane-cli arcane; do command -v "$c" >/dev/null && { ARCANE_CLI=$c; break; }; done
fi
[[ -n ${ARCANE_CLI:-} ]] || { echo "missing dependency: arcane-cli" >&2; exit 1; }
export ARCANE_CLI
for c in jq curl gum; do command -v "$c" >/dev/null || { echo "missing dependency: $c" >&2; exit 1; }; done

# ── config ──────────────────────────────────────────────────────────────────
cfg_get() {
  [[ -r $CFG ]] || return 0
  sed -nE "s/^[[:space:]]*($1)[[:space:]]*:[[:space:]]*[\"']?([^\"' #]+).*/\2/Ip" "$CFG" | head -n1
}
ARCANE_URL="${ARCANE_URL:-$(cfg_get 'server[-_]?url')}"
ARCANE_API_KEY="${ARCANE_API_KEY:-$(cfg_get 'api[-_]?key')}"
ARCANE_URL="${ARCANE_URL%/}"; ARCANE_URL="${ARCANE_URL%/api}"
[[ -n $ARCANE_URL ]] || die "no server URL (set ARCANE_URL or '$ARCANE_CLI config set server-url …')"
[[ -n ${ARCANE_TOKEN:-}${ARCANE_API_KEY} ]] || die "no API key (set ARCANE_API_KEY or '$ARCANE_CLI config set api-key …')"

TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT
CANDS="$TMP/candidates.tsv"; RESULTS="$TMP/results.tsv"; : >"$CANDS"; : >"$RESULTS"

# Lower-case every JSON key (Arcane/Docker mix camelCase and PascalCase) and
# strip the {success,data,pagination} envelope so jq filters below stay simple.
# shellcheck disable=2089
JQ_NORM='
def lc: walk(if type=="object" then with_entries(.key |= ascii_downcase) else . end);
lc
| if type=="object" and has("data") and (has("id") | not) then .data else . end
| if type=="object" and has("items") and (has("id") | not) then .items else . end
| if type=="object" and (has("id") | not)
     and ([.agents, .environments, .containers, .projects, .images, .results] | map(select(type=="array")) | length) == 1
  then [.agents, .environments, .containers, .projects, .images, .results][] | select(type=="array")
  else . end'

# shellcheck disable=2090
export ARCANE_URL ARCANE_API_KEY AUTH_HEADER JQ_NORM DEBUG_DIR TMP POLL SCAN_TIMEOUT PATCH_TIMEOUT
export ARCANE_TOKEN="${ARCANE_TOKEN:-}"

dbg() {
  [[ -n $DEBUG_DIR ]] || return 0
  local f; f="$DEBUG_DIR/$(date +%s%N)-$(tr -c 'A-Za-z0-9._-' '_' <<<"$1" | cut -c1-80).json"
  printf '%s\n' "$2" >"$f"
}

# arcane CLI → normalized JSON
acli_json() {
  local out rc
  out=$("$ARCANE_CLI" --output json --no-color --yes "$@" 2>"$TMP/acli.err"); rc=$?
  dbg "cli $*" "$out"
  if ((rc)); then cat "$TMP/acli.err" >&2; return "$rc"; fi
  jq -c "$JQ_NORM" <<<"$out" 2>/dev/null || { echo "non-JSON from '$ARCANE_CLI $*'" >&2; return 1; }
}

# plain CLI call (text output), non-interactive
# shellcheck disable=2329
cli() { "$ARCANE_CLI" --no-color --yes "$@"; }

# raw REST (for things the CLI doesn't expose, e.g. image patching).
# API_SCOPE is "agents" or "environments" depending on the server version (probed below).
api() {
  local method=$1 path=$2 body=${3:-} resp code
  local -a h=(-H "Accept: application/json")
  if [[ -n $ARCANE_TOKEN ]]; then h+=(-H "Authorization: Bearer $ARCANE_TOKEN")
  else h+=(-H "$AUTH_HEADER: $ARCANE_API_KEY"); fi
  [[ -n $body ]] && h+=(-H "Content-Type: application/json" --data "$body")
  resp=$(curl -sS -m 300 -X "$method" "${h[@]}" -w $'\n%{http_code}' "$ARCANE_URL/api$path") || return 1
  code=${resp##*$'\n'}; resp=${resp%$'\n'*}
  dbg "api $method $path" "$resp"
  if ((code >= 400)); then printf 'HTTP %s on %s %s: %s\n' "$code" "$method" "$path" "${resp:0:300}" >&2; return 1; fi
  jq -c "$JQ_NORM" <<<"${resp:-null}" 2>/dev/null || printf '%s\n' "$resp"
}

image_id() { acli_json --agent "$1" images get "$2" 2>/dev/null | jq -r '.id // empty'; }

# shellcheck disable=2329
wait_scan() {  # env ref [image-id] → prints the scan summary JSON once completed
  local end=$((SECONDS + SCAN_TIMEOUT)) s st
  while ((SECONDS < end)); do
    s=$(acli_json --agent "$1" images vulnerabilities image "$2" --summary 2>/dev/null) || s='{}'
    # ignore a summary that belongs to a different (older) image than the one we pulled
    st=$(jq -r --arg iid "${3:-}" 'if $iid != "" and (.imageid // "") != "" and .imageid != $iid then "stale"
                                   else (.status // "") | ascii_downcase end' <<<"$s" 2>/dev/null)
    case $st in completed|complete|success|succeeded|done) printf '%s\n' "$s"; return 0 ;; failed|error) return 1 ;; esac
    sleep "$POLL"
  done
  return 1
}

# shellcheck disable=2329
scan_image() {  # env ref [image-id] → trigger a scan, wait, print summary JSON
  cli --agent "$1" images vulnerabilities scan "$2" >/dev/null 2>&1
  wait_scan "$@"
}

# patch records (the list is oldest-first; sort params are a harmless hint if unsupported)
patch_list() {
  api GET "/$API_SCOPE/$1/images/patches?limit=100&sort=createdAt&order=desc" 2>/dev/null \
    | jq -c 'if type=="array" then . else [] end' 2>/dev/null || echo '[]'
}

# shellcheck disable=2329
wait_patch() {  # eid patch-id upstream-ref upstream-image-id patched-ref patched-id-before old-ids-json
  local end=$((SECONDS + PATCH_TIMEOUT)) rec st now
  while ((SECONDS < end)); do
    rec=$(patch_list "$1" | jq -c --arg id "$2" --arg ref "$3" --arg iid "$4" --arg pref "$5" --argjson old "${7:-[]}" '
      def n: tostring | sub("^docker\\.io/"; "") | sub("^library/"; "");
      (map(select($id != "" and (.id|tostring) == $id)) | first)
      // (map(select(((.id|tostring) as $i | $old | index($i) | not)
                    and ((.originalref // "" | n) == ($ref|n) or (.patchedref // "" | n) == ($pref|n)
                         or (.originalimageid // "") == $iid))) | last)
      // {}' 2>/dev/null)
    [[ -n $rec ]] || rec='{}'
    st=$(jq -r '(.status // "") | ascii_downcase' <<<"$rec")
    case $st in
      completed|complete|success|succeeded) echo "$rec"; return 0 ;;
      failed|error|cancelled|canceled)      echo "$rec"; return 1 ;;
      "") # record not visible (paging/order): the -patched tag moving means it finished
          now=$(image_id "$1" "$5")
          if [[ -n $now && $now != "$6" ]]; then echo '{"status":"completed","note":"detected via new patched image"}'; return 0; fi ;;
    esac
    sleep "$POLL"
  done
  echo '{"status":"timeout"}'; return 1
}
export -f dbg acli_json cli api image_id wait_scan scan_image patch_list wait_patch

# HTTP status only (for probing)
api_status() {
  local -a h=()
  if [[ -n $ARCANE_TOKEN ]]; then h=(-H "Authorization: Bearer $ARCANE_TOKEN"); else h=(-H "$AUTH_HEADER: $ARCANE_API_KEY"); fi
  curl -s -o /dev/null -m 30 -w '%{http_code}' "${h[@]}" "$ARCANE_URL/api$1"
}

# Run a command (or exported function) behind a gum spinner; output → $SPIN_OUT
SPIN_OUT=""
spin() {
  local title=$1; shift
  local out="$TMP/spin.$RANDOM"
  gum spin --spinner dot --title "$title" -- bash -c '"$@" >"$0" 2>&1' "$out" "$@"
  local rc=$?
  SPIN_OUT=$(<"$out"); return "$rc"
}

record() { printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" >>"$RESULTS"; }  # status env target detail

# ── 1. discover ─────────────────────────────────────────────────────────────
envs=$(acli_json agents list --all 2>/dev/null || acli_json agents list) \
  || die "could not list agents (check '$ARCANE_CLI doctor')"
# Search the whole response for agent-shaped objects, so the exact JSON layout doesn't matter.
mapfile -t ENVS < <(jq -r '[.. | objects | select(has("id") and has("name")
                                  and (has("apiurl") or has("enabled") or has("status")))]
                           | unique_by(.id|tostring)[] | select(.enabled != false and .enabled != "false")
                           | [(.id|tostring), (.name|tostring)] | @tsv' <<<"$envs")
if ((${#ENVS[@]} == 0)); then
  warn "raw '$ARCANE_CLI agents list --output json' response (first 600 chars):"
  "$ARCANE_CLI" --output json --no-color agents list --all 2>&1 | head -c 600 >&2; echo >&2
  die "no agents found in that JSON — paste the above so the parser can be fixed"
fi
info "agents: $(printf '%s\n' "${ENVS[@]}" | cut -f2 | paste -sd' ' -)"

# Which REST prefix does this server use for per-agent routes? (only needed for patching)
API_SCOPE=""
for s in agents environments; do
  code=$(api_status "/$s/${ENVS[0]%%$'\t'*}/images/patches?limit=1")
  case $code in
    2??) API_SCOPE=$s; break ;;
    401|403) die "Arcane rejected the API key (HTTP $code, header '$AUTH_HEADER'). Set ARCANE_API_KEY / ARCANE_AUTH_HEADER." ;;
  esac
done
[[ -n $API_SCOPE ]] || warn "couldn't find Arcane's image-patch API — patched images will be reported, not patched (try --debug)"
export API_SCOPE

# "name<TAB>image-id" for every container on the agent
container_images() {
  acli_json --agent "$1" containers list --all 2>/dev/null | jq -r '(if type=="array" then . else [] end)[]
    | [((.names // [.name // ""]) | if type=="array" then .[0] else . end | tostring | ltrimstr("/")), (.imageid // ""),
       ((.state // "") | ascii_downcase)] | @tsv'
}

# names of containers in CONTS that exist but aren't running
down_conts() {  # eid conts
  [[ -n $2 ]] || return 0
  awk -F'\t' -v want="$(tr ';' '\n' <<<"$2" | awk -F'|' 'NF { print $2 }' | paste -sd'|' -)" '
    BEGIN { n = split(want, w, "|"); for (i = 1; i <= n; i++) W[w[i]] = 1 }
    ($1 in W) && $3 != "" && $3 != "running" { print $1 }' <<<"$(container_images "$1")"
}

# names of containers in CONTS that exist but don't run image ID EXPECTED
stale_conts() {  # eid conts expected-image-id
  [[ -n $3 && -n $2 ]] || return 0
  awk -F'\t' -v want="$(tr ';' '\n' <<<"$2" | awk -F'|' 'NF { print $2 }' | paste -sd'|' -)" -v id="$3" '
    BEGIN { n = split(want, w, "|"); for (i = 1; i <= n; i++) W[w[i]] = 1 }
    ($1 in W) && $2 != id { print $1 }' <<<"$(container_images "$1")"
}

# Completed patches that produced PATCHED-REF, newest first (server-side sort; createdAt
# strings mix UTC and local offsets, so don't re-sort them here). Uses Arcane's search, so
# history older than the newest 100 patches (of all images) is still found.
patch_records() {  # eid patched-ref
  local name=${2##*/}; name=${name%%[:@]*}
  api GET "/$API_SCOPE/$1/images/patches?limit=50&sort=createdAt&order=desc&search=$(jq -rn --arg s "$name" '$s|@uri')" 2>/dev/null \
    | jq -c --arg p "$2" '
        def n: tostring | sub("^(docker\\.io|index\\.docker\\.io|registry-1\\.docker\\.io)/"; "") | sub("^library/"; "");
        if type=="array" then . else [] end
        | map(select(((.status // "") | ascii_downcase) == "completed" and ((.patchedref // "") | n) == ($p | n)))' \
        2>/dev/null || echo '[]'
}

# "imageid digest" of the upstream image the current -patched tag was last built from
patch_source() {  # eid patched-ref
  [[ -n $API_SCOPE ]] || return 0
  patch_records "$1" "$2" | jq -r '.[0] // empty | "\(.originalimageid // "") \((.originaldigest // "") | sub("^[^@]*@"; ""))"'
}

# Was the current -patched tag built from upstream image UP (an image ID or registry digest)?
# yes / no / unknown (no patch history). Arcane often leaves patchedImageId empty, so the
# newest completed patch for that tag is taken as what the tag holds.
patched_from() {  # eid patched-ref upstream-id-or-digest
  local src; src=$(patch_source "$1" "$2")
  [[ -n ${src// } ]] || { echo unknown; return; }
  [[ -n $3 && " $src " == *" $3 "* ]] && echo yes || echo no
}

discover_env() {
  local eid=$1 en=$2 cl ul pl
  if ((REFRESH)); then
    spin "[$en] checking registries for updates…" cli --agent "$eid" images updates check --all \
      || warn "[$en] registry re-check failed, using cached update info"
  fi
  spin "[$en] reading containers…" acli_json --agent "$eid" containers list --all \
    || { record fail "$en" "(agent)" "could not list containers: ${SPIN_OUT:0:200}"; return; }
  cl=$SPIN_OUT
  ul=$(acli_json --agent "$eid" containers updates --all 2>/dev/null) || ul='[]'
  pl=$(acli_json --agent "$eid" projects list --all 2>/dev/null)      || pl='[]'

  # Once a pull or patch moves a container's tag to a newer image, Docker lists that container
  # by its old image *ID* (sha256:…). Recover the ref it was created from, or a patched
  # container looks unpatched and an outdated one shows up as a bare digest.
  local fix='{}' id ref
  while read -r id; do
    [[ -n $id ]] || continue
    ref=$(acli_json --agent "$eid" containers get "$id" 2>/dev/null | jq -r '.image // empty' 2>/dev/null)
    [[ -n $ref && ! $ref =~ ^(sha256:)?[0-9a-f]{64}$ ]] && fix=$(jq -c --arg i "$id" --arg r "$ref" '.[$i] = $r' <<<"$fix")
  done < <(jq -r 'if type=="array" then .[] else empty end
                  | select((.image // "") | test("^(sha256:)?[0-9a-f]{64}$")) | .id' <<<"$cl"$'\n'"$ul" 2>/dev/null | sort -u)
  if [[ $fix != '{}' ]]; then
    cl=$(jq -c --argjson f "$fix" 'if type=="array" then map(.image = ($f[.id] // .image)) else . end' <<<"$cl")
    ul=$(jq -c --argjson f "$fix" 'if type=="array" then map(.image = ($f[.id] // .image)) else . end' <<<"$ul")
  fi

  # columns: agent_id agent_name kind image upstream info containers(id|name|project_id|service;…)
  # (no empty fields: bash `read` collapses consecutive tabs)
  # shellcheck disable=2016
  local common='
    ($pl | if type=="array" then . else [] end) as $pa
    | ($pa | map({key: (.name // ""), value: (.id|tostring)}) + map(select(.dirname) | {key: .dirname, value: (.id|tostring)})
           | from_entries) as $pid
    | ([$pa[] | (.id|tostring) as $p | (.runtimeservices // [])[] | select((.containerid // "") != "")
        | {key: (.containerid[0:12]), value: {p: $p, s: (.name // "")}}] | from_entries) as $byc
    | def upd: (.currentversion // "") as $c | (.latestversion // "") as $l
        | if $l != "" and $l != $c then (if $c == "" then $l else "\($c) → \($l)" end)
          else (if $c == "" then "" else "\($c), " end) + "new digest "
               + ((.latestdigest // "") | ltrimstr("sha256:") | .[0:12]) end;
      def cname: (((.names // [.name // .id]) | if type=="array" then .[0] else . end) // "" | tostring | ltrimstr("/"));
      def proj:  (((.labels // {})["com.docker.compose.project"])
                  // (if (.projectname|type)=="string" then .projectname else null end)
                  // (if (.project|type)=="string" then .project else "" end));
      def svc:   (((.labels // {})["com.docker.compose.service"]) // .servicename // .service // "" | tostring);
      def cref:  ($byc[(.id // "")[0:12]] // {}) as $m
                 | "\(.id)|\(cname)|\($m.p // $pid[proj] // "")|\(svc | if . == "" then ($m.s // "") else . end)";'

  # regular images with an update (not blocked by cool-down)
  jq -r --argjson pl "$pl" --arg sfx "-$PATCH_SUFFIX" --arg eid "$eid" --arg en "$en" "$common"'
    (if type=="array" then . else [] end)
    | map(select(.updateinfo.hasupdate == true and .updateinfo.blocked != true
                 and ((.image // "") | endswith($sfx) | not)))
    | group_by(.image)[]
    | (.[0].updateinfo) as $u
    | [$eid, $en, "regular", .[0].image, "-",
       ($u | upd),
       (map(cref) | join(";"))] | @tsv' <<<"$ul" >>"$CANDS"

  # patched images: check their *upstream* ref. Arcane treats -patched tags as local
  # builds, so it never reports them outdated. "Upstream current" isn't enough either: an
  # earlier run may have pulled upstream without the patch or the redeploy landing.
  local row img up chk tag upid stale latest
  while IFS=$'\t' read -r img conts; do
    [[ -n $img ]] || continue
    up=${img%-"$PATCH_SUFFIX"}
    chk=$(acli_json --agent "$eid" images updates check "$up" 2>/dev/null) || chk='{}'
    case $(jq -r 'if .hasupdate == true then "yes" elif .hasupdate == false and ((.error // "") == "") then "no" else "unknown" end' <<<"$chk") in
      yes) row="upstream $(jq -r "$common"' upd' --argjson pl '[]' <<<"$chk")" ;;
      no)  tag=$(image_id "$eid" "$img"); upid=$(image_id "$eid" "$up")
           stale=$(stale_conts "$eid" "$conts" "$tag" | paste -sd' ' -)
           # Without a local upstream image (e.g. pruned as unused) Arcane has nothing to
           # compare and says "no update": compare the registry digest with what we patched.
           latest=$(jq -r '.latestdigest // empty' <<<"$chk")
           if [[ -z $upid ]]; then
             case $(patched_from "$eid" "$img" "$latest") in
               no)      row="upstream has a new image (${latest:7:12}) since -$PATCH_SUFFIX was built (will pull + patch)" ;;
               unknown) row="upstream not pulled locally and no patch history (will pull to find out)" ;;
               *)       row="" ;;
             esac
           elif [[ $(patched_from "$eid" "$img" "$upid") == no ]]; then
             row="upstream already pulled, but -$PATCH_SUFFIX was built from an older image (will re-patch)"
           else row=""; fi
           if [[ -n $row ]]; then :
           elif [[ -n $stale ]]; then
             row="-$PATCH_SUFFIX image is newer than what's running in: $stale (will redeploy)"
           else
             record skip "$en" "$img" "patched; upstream already current"; continue
           fi ;;
      *)   row="upstream status unknown (will pull to find out)" ;;
    esac
    printf '%s\t%s\tpatched\t%s\t%s\t%s\t%s\n' "$eid" "$en" "$img" "$up" "$row" "$conts" >>"$CANDS"
  done < <(jq -r --argjson pl "$pl" --arg sfx "-$PATCH_SUFFIX" "$common"'
    (if type=="array" then . else [] end)
    | map(select((.image // "") | endswith($sfx)))
    | group_by(.image)[] | [.[0].image, (map(cref) | join(";"))] | @tsv' <<<"$cl")
}

for e in "${ENVS[@]}"; do
  IFS=$'\t' read -r eid en <<<"$e"
  if [[ -n $ONLY_ENV ]] && [[ ",$ONLY_ENV," != *",$en,"* && ",$ONLY_ENV," != *",$eid,"* ]]; then continue; fi
  discover_env "$eid" "$en"
done

mapfile -t ROWS <"$CANDS"

# ── 2. choose ───────────────────────────────────────────────────────────────
summary() {
  local n ok wrn skip fail
  ok=$(grep -c '^ok' "$RESULTS"); wrn=$(grep -c '^warn' "$RESULTS")
  skip=$(grep -c '^skip' "$RESULTS"); fail=$(grep -c '^fail' "$RESULTS")
  echo
  gum style --border rounded --padding "0 2" --bold --border-foreground 212 \
    "Arcane update run — $(date '+%F %R')" "✔ $ok done   ! $wrn warnings   ⏭ $skip skipped   ✗ $fail failed"
  if [[ -s $RESULTS ]]; then
    sort -t$'\t' -k1,1r -k2,2 "$RESULTS" | awk -F'\t' '
      { icon = ($1=="ok") ? "✔" : ($1=="skip") ? "⏭" : ($1=="warn") ? "!" : "✗";
        printf "%s  %-12.12s  %-50s  %s\n", icon, $2, $3, $4 }'
  fi
  mkdir -p "$STATE_DIR" && cp "$RESULTS" "$STATE_DIR/last-run.tsv"
  n=$(grep -c . "$RESULTS"); ((n)) && info "(log: $STATE_DIR/last-run.tsv)"
}

if ((${#ROWS[@]} == 0)); then
  gum style --foreground 82 "Everything is up to date across ${#ENVS[@]} agent(s)."
  summary; exit 0
fi

labels=()
for i in "${!ROWS[@]}"; do
  IFS=$'\t' read -r _ en kind img _ inf conts <<<"${ROWS[i]}"
  n=$(tr ';' '\n' <<<"$conts" | grep -c .)
  labels+=("$(printf '%02d │ %-12.12s │ %-7s │ %s  [%s] (%d ctr)' $((i+1)) "$en" "$kind" "$img" "$inf" "$n" | tr ',' ' ')")
done

gum style --bold "Found ${#ROWS[@]} update(s):"
printf '  %s\n' "${labels[@]}"
if ((AUTO_PATCH)) && [[ -n $API_SCOPE ]]; then
  info "  each new image is scanned; compose services with fixable OS vulns${PATCH_SEVERITY:+ ($PATCH_SEVERITY)} get a Copacetic"
  info "  -$PATCH_SUFFIX image (compose switched + project redeployed); --no-auto-patch turns this off"
fi
echo

SELECTED=()
if ((ASSUME_YES)); then
  SELECTED=("${!ROWS[@]}")
else
  chosen=$(printf '%s\n' "${labels[@]}" | gum choose --no-limit --height 30 \
            --header "Space = toggle (unchecked = ignore this run), Enter = continue" \
            --selected "$(IFS=,; echo "${labels[*]}")") || { warn "cancelled"; exit 130; }
  while read -r line; do [[ -n $line ]] && SELECTED+=($((10#${line%% *} - 1))); done <<<"$chosen"
fi

declare -A IS_SEL=(); for i in "${SELECTED[@]}"; do IS_SEL[$i]=1; done
for i in "${!ROWS[@]}"; do
  [[ -n ${IS_SEL[$i]:-} ]] && continue
  IFS=$'\t' read -r _ en _ img _ _ _ <<<"${ROWS[i]}"; record skip "$en" "$img" "ignored by you"
done

if ((${#SELECTED[@]} == 0)); then info "Nothing selected."; summary; exit 0; fi
if ((DRY_RUN)); then
  gum style --foreground 214 "Dry run — would update ${#SELECTED[@]} item(s); nothing changed."
  summary; exit 0
fi
((ASSUME_YES)) || gum confirm "Update ${#SELECTED[@]} item(s) now?" || { warn "aborted"; exit 1; }

# ── 3. apply ────────────────────────────────────────────────────────────────

projects_of() {  # conts → unique "pid" lines (non-empty)
  tr ';' '\n' <<<"$1" | awk -F'|' '$3 != "" && !s[$3]++ { print $3 }'
}
standalone_of() { tr ';' '\n' <<<"$1" | awk -F'|' 'NF && $3 == "" { print $2 }'; }
conts_in() { tr ';' '\n' <<<"$1" | awk -F'|' -v p="$2" 'NF && $3 == p' | paste -sd';' -; }  # conts pid ("" = standalone)
pname() { jq -r --arg id "$2" '.[]? | select((.id|tostring)==$id) | .name' <<<"${PROJ_CACHE[$1]:-[]}" | head -n1; }
declare -A PROJ_CACHE=()

# the tag Arcane/Copacetic gives the patched copy of REF (we pass the suffix explicitly)
patched_ref_of() {
  [[ $1 == *@* ]] && return 1   # digest-pinned: no tag to suffix
  if [[ ${1##*/} == *:* ]]; then echo "$1-$PATCH_SUFFIX"; else echo "$1:latest-$PATCH_SUFFIX"; fi
}

# Arcane's updater (projects upgrade / containers update), JSON output so a failure can be
# explained: the CLI itself only says "updater failed for N resources".
# shellcheck disable=2329
ucli() { "$ARCANE_CLI" --output json --no-color --yes "$@"; }
export -f ucli
updater_err() {  # SPIN_OUT of a failed ucli run → one-line reason
  local j msg
  j=$(awk '/^[{[]/ { f = 1 } f { print } /^[}\]]/ { if (f) exit }' <<<"$SPIN_OUT")
  msg=$(jq -r '[.. | objects | select(has("resourceType") and ((.error // "") != "" or .status == "failed"))
               | "\(.resourceName // .resourceId): \(.error // .status)"] | join("; ")' <<<"$j" 2>/dev/null)
  [[ -n $msg ]] || msg=$(grep -v '^[[:space:]]*$' <<<"$SPIN_OUT" | tail -n1)
  msg=${msg#"${msg%%[![:space:]]*}"}; echo "${msg:0:200}"
}

# Update containers/services using IMG the normal way (Arcane pulls + recreates).
# Sets UP_OK (count) and UP_ERRS instead of recording, so callers can label the result.
upgrade_conts() {  # eid en img conts
  local eid=$1 en=$2 img=$3 conts=$4 c cid cname cproj csvc pid p cs
  local -A svcs=(); local okn=0 errs=()
  IFS=';' read -ra cs <<<"$conts"
  for c in "${cs[@]}"; do
    IFS='|' read -r cid cname cproj csvc <<<"$c"
    [[ -n $cid ]] || continue
    if [[ -n $cproj && -n $csvc ]]; then
      [[ " ${svcs[$cproj]:-} " == *" $csvc "* ]] || svcs[$cproj]+="${svcs[$cproj]:+ }$csvc"
    elif spin "[$en] updating $cname → $img…" ucli --agent "$eid" containers update "$cid"; then
      okn=$((okn+1))
    else
      errs+=("$cname: $(updater_err)")
    fi
  done
  # compose: upgrade only the services that use this image
  for pid in "${!svcs[@]}"; do
    p=$(pname "$eid" "$pid"); p=${p:-$pid}
    # shellcheck disable=2086
    if spin "[$en] upgrading $p (${svcs[$pid]})…" ucli --agent "$eid" projects upgrade "$pid" ${svcs[$pid]}; then
      okn=$((okn+1))
    else
      errs+=("$p: $(updater_err)")
    fi
  done
  UP_OK=$okn UP_ERRS=$(IFS=';'; echo "${errs[*]}")
}

# ── deploy queue ─────────────────────────────────────────────────────────────
# Compose edits and rebuilt -patched images don't deploy right away: each one is queued for
# its project, and every queued project is deployed once at the end of a pass, however many
# of its images changed. Afterwards the running containers decide what worked: Arcane can
# report a failed deploy although every service was recreated (e.g. a one-shot helper that
# exits 0), and can report success while compose kept an old container.
declare -a DQ_KEYS=()
declare -A DQ_ACT=() DQ_ITEMS=()
US=$'\x1f'  # item field separator (not whitespace, so empty fields survive `read`)

# action: up (recreate what changed, no pull) or redeploy (pull + recreate); a project gets
# redeploy if any of its items asked for it. want = image ID the item's containers must run
# ("" = don't check). Records "okst en img oklabel" or "fail en img failprefix…" later.
queue_deploy() {  # eid en pid label img want conts action okst oklabel failprefix
  local k="$1|$3"
  [[ -n ${DQ_ACT[$k]:-} ]] || { DQ_KEYS+=("$k"); DQ_ACT[$k]=up; }
  [[ $8 == redeploy ]] && DQ_ACT[$k]=redeploy
  DQ_ITEMS[$k]+="$2$US$4$US$5$US$6$US$7$US$9$US${10}$US${11}"$'\n'
  info "[$2] $4: deploy queued ($5)"
}

dq_err() { grep -v '^[[:space:]]*$' <<<"$SPIN_OUT" | tail -n1 | sed 's/^[[:space:]]*//' | cut -c1-160; }

flush_deploys() {
  local k eid pid en p a1 a2 err n i stale any line okst oklabel failp img want conts down
  local -a items st
  for k in "${DQ_KEYS[@]}"; do
    eid=${k%%|*} pid=${k#*|}
    mapfile -t items < <(printf '%s' "${DQ_ITEMS[$k]}")
    IFS=$US read -r en p _ <<<"${items[0]}"
    n=${#items[@]}; a1=${DQ_ACT[$k]}; err=""
    if [[ $a1 == up ]]; then a2=redeploy; else a2=up; fi
    if ! spin "[$en] $p: $a1 ($n image(s))…" cli --agent "$eid" projects "$a1" "$pid"; then
      err=$(dq_err)
      # redeploy also pulls; a local-only -patched tag can make that fail, so try the other action
      if spin "[$en] $p: $a1 failed, trying $a2…" cli --agent "$eid" projects "$a2" "$pid"; then err=""; else err=$(dq_err); fi
    fi
    # which items' containers aren't on their new image yet?
    st=(); any=0
    for i in "${!items[@]}"; do
      IFS=$US read -r _ _ img want conts _ <<<"${items[i]}"
      st[i]=$(stale_conts "$eid" "$conts" "$want" | paste -sd' ' -); [[ -n ${st[i]} ]] && any=1
    done
    if ((any)) && [[ -n $API_SCOPE ]]; then
      warn "[$en] $p: $(printf '%s ' "${st[@]}")still on the old image after deploy; force-recreating"
      spin "[$en] $p: force-recreating…" api POST "/$API_SCOPE/$eid/projects/$pid/deploy?action=up" '{"forceRecreate":true,"pullPolicy":"never"}'
      for i in "${!items[@]}"; do
        IFS=$US read -r _ _ img want conts _ <<<"${items[i]}"
        st[i]=$(stale_conts "$eid" "$conts" "$want" | paste -sd' ' -)
      done
    fi
    any=0
    for i in "${!items[@]}"; do
      IFS=$US read -r _ _ img want conts okst oklabel failp <<<"${items[i]}"
      if [[ -n ${st[i]} ]]; then
        record fail "$en" "$img" "$failp${err:+deploy failed: $err; }still running the old image: ${st[i]}"; continue
      fi
      if [[ -n $err ]]; then
        down=""; [[ -n $want ]] && down=$(down_conts "$eid" "$conts" | paste -sd' ' -)
        if [[ -z $want || -n $down ]]; then
          record fail "$en" "$img" "${failp}deploy failed: $err${down:+; not running: $down}"; continue
        fi
      fi
      record "$okst" "$en" "$img" "$oklabel"; any=1
    done
    ((any)) && [[ -n $err ]] && record warn "$en" "$p" "Arcane reported '$err' on deploy, but the updated containers are running their new images"
  done
  DQ_KEYS=(); DQ_ACT=(); DQ_ITEMS=()
}

# Rewrite every `image:` line in a project's main compose file that refers to FROM:
#   mode=patch   → append "-<suffix>" to the tag (":latest-<suffix>" if untagged)
#   mode=unpatch → strip "-<suffix>"
# docker.io/, library/ and implicit :latest spelling differences are tolerated; the
# file keeps its own spelling. Saves via Arcane. On failure RT_ERR says why.
retarget_compose() {  # eid pid from mode
  local eid=$1 pid=$2 from=$3 mode=$4 cc="" f rc
  RT_ERR=""
  [[ -z $API_SCOPE ]] || cc=$(api GET "/$API_SCOPE/$eid/projects/$pid/compose" 2>/dev/null | jq -r '.composecontent // empty' 2>/dev/null)
  [[ -n $cc || -z $API_SCOPE ]] || cc=$(api GET "/$API_SCOPE/$eid/projects/$pid" 2>/dev/null | jq -r '.composecontent // empty' 2>/dev/null)
  [[ -n $cc ]] || cc=$(acli_json --agent "$eid" projects get "$pid" 2>/dev/null | jq -r '.composecontent // empty')
  [[ -n $cc ]] || { RT_ERR="couldn't read compose file"; return 1; }
  f="$TMP/compose.$pid.$RANDOM.yaml"
  awk -v from="$from" -v mode="$mode" -v sfx="-$PATCH_SUFFIX" '
    function norm(r) {
      sub(/^(docker\.io|index\.docker\.io|registry-1\.docker\.io)\//, "", r); sub(/^library\//, "", r)
      if (r !~ /@/ && r !~ /:[^\/]*$/) r = r ":latest"
      return r
    }
    BEGIN { nf = norm(from) }
    match($0, /^[[:space:]]*image:[[:space:]]*/) {
      pre = substr($0, 1, RLENGTH); r = substr($0, RLENGTH + 1); tail = ""; q = ""
      if (match(r, /[[:space:]]+(#.*)?$/)) { tail = substr(r, RSTART); r = substr(r, 1, RSTART - 1) }
      if (r ~ /^["\047].*["\047]$/) { q = substr(r, 1, 1); r = substr(r, 2, length(r) - 2) }
      if (norm(r) == nf) {
        if (mode == "patch") to = (r ~ /:[^\/]*$/) ? r sfx : r ":latest" sfx
        else { to = r; if (substr(to, length(to) - length(sfx) + 1) == sfx) to = substr(to, 1, length(to) - length(sfx)) }
        print pre q to q tail; n++; next
      }
    }
    { print } END { exit(n ? 0 : 3) }' <<<"$cc" >"$f"; rc=$?
  if ((rc == 3)); then
    RT_ERR="'$from' not in the main compose file; its image: lines are: $(sed -nE 's/^[[:space:]]*image:[[:space:]]*//p' <<<"$cc" | paste -sd',' - | cut -c1-200)"
    return 3
  fi
  ((rc == 0)) || { RT_ERR="couldn't rewrite compose file"; return 1; }
  cmp -s "$f" <(printf '%s\n' "$cc") && return 0
  if ! spin "saving compose file…" cli --agent "$eid" projects update "$pid" --file "$f"; then
    RT_ERR="compose update failed: $(tail -n1 <<<"$SPIN_OUT" | cut -c1-160)"; return 1
  fi
}

# Switch every project in CONTS from IMG to its -patched / plain upstream tag and queue a deploy.
# Projects that can't be switched are left to the caller via SWITCH_FAILED (a conts list).
switch_projects() {  # eid en img mode conts label [status-if-ok]
  local eid=$1 en=$2 img=$3 mode=$4 conts=$5 label=$6 st=${7:-ok} pid p want to
  SWITCH_FAILED=""
  if [[ $mode == patch ]]; then want=$(image_id "$eid" "$(patched_ref_of "$img")") to="-$PATCH_SUFFIX"
  else want=$(image_id "$eid" "${img%-"$PATCH_SUFFIX"}") to=upstream; fi
  while read -r pid; do
    [[ -n $pid ]] || continue
    p=$(pname "$eid" "$pid"); p=${p:-$pid}
    if ! retarget_compose "$eid" "$pid" "$img" "$mode"; then
      record warn "$en" "$p" "$img: couldn't switch compose ($mode): $RT_ERR"
      SWITCH_FAILED+="${SWITCH_FAILED:+;}$(conts_in "$conts" "$pid")"; continue
    fi
    queue_deploy "$eid" "$en" "$pid" "$p" "$img" "$want" "$(conts_in "$conts" "$pid")" up \
      "$st" "$label; compose → $to, deployed $p" "$p: compose switched ($mode), but "
  done < <(projects_of "$conts")
}

# The scan's count of vulns Copacetic can fix — the same rule as Arcane's fixableCount
# (class os-pkgs with a fixedVersion), minus ignored ones. Prints a number or "?" (unknown).
fixable_count() {  # eid ref summary-json
  local total list
  local -a sev=(); [[ -n $PATCH_SEVERITY ]] && sev=(--severity "$PATCH_SEVERITY")
  total=$(jq -r '.summary.total // empty' <<<"$3" 2>/dev/null)
  [[ $total == 0 ]] && { echo 0; return; }
  list=$(acli_json --agent "$1" images vulnerabilities image "$2" --all "${sev[@]}" 2>/dev/null) || { echo '?'; return; }
  jq -r --arg filtered "${PATCH_SEVERITY:+1}" '
    [.. | objects | select(has("vulnerabilityid") and has("pkgname"))] as $v
    | if ($v | length) == 0 then (if $filtered == "1" then "0" else "?" end)
      elif ($v | any(has("class")) | not) then "?"
      else [$v[] | select(.class == "os-pkgs" and ((.fixedversion // "") | test("\\S")) and .ignored != true)] | length
      end' <<<"$list" 2>/dev/null || echo '?'
}

# Scan an image we just pulled. Sets SCAN_FX to the fixable count ("?" if unknown).
scan_fixable() {  # eid en ref image-id
  SCAN_FX='?'
  if spin "[$2] scanning $3 for vulnerabilities…" scan_image "$1" "$3" "$4"; then
    SCAN_FX=$(fixable_count "$1" "$3" "$(tail -n1 <<<"$SPIN_OUT")")
  else
    warn "[$2] scan of $3 didn't complete cleanly"
  fi
}

# Copacetic-patch image IID (tagged REF) into PREF. 0 = a new patched image was built.
# Sets PATCH_REC (patch record JSON) and PATCH_ERR.
run_patch() {  # eid en ref iid pref
  local eid=$1 en=$2 ref=$3 iid=$4 pref=$5 pre_p post_p resp patch_id old_ids
  PATCH_REC='{}' PATCH_ERR=""
  pre_p=$(image_id "$eid" "$pref")
  old_ids=$(patch_list "$eid" | jq -c 'map(.id|tostring)' 2>/dev/null) || old_ids='[]'
  # scanId → "report" mode: patch exactly the packages the scan flagged (what the UI does);
  # without a stored report fall back to updating all outdated OS packages.
  resp=$(api POST "/$API_SCOPE/$eid/images/$iid/patch" "$(jq -nc --arg s "$iid" --arg x "$PATCH_SUFFIX" '{scanId: $s, suffix: $x}')" 2>"$TMP/patch.err") \
    || resp=$(api POST "/$API_SCOPE/$eid/images/$iid/patch" "$(jq -nc --arg x "$PATCH_SUFFIX" '{suffix: $x}')" 2>"$TMP/patch.err")
  if [[ -z $resp ]]; then PATCH_ERR=$(<"$TMP/patch.err"); return 1; fi
  patch_id=$(jq -r '.id // .patch.id // empty' <<<"$resp" 2>/dev/null)
  spin "[$en] patching $ref with Copacetic (this can take a while)…" wait_patch "$eid" "$patch_id" "$ref" "$iid" "$pref" "$pre_p" "${old_ids:-[]}"
  PATCH_REC=$(tail -n1 <<<"$SPIN_OUT"); [[ -n $PATCH_REC ]] || PATCH_REC='{}'
  post_p=$(image_id "$eid" "$pref")
  if [[ $(jq -r '(.status // "")|ascii_downcase' <<<"$PATCH_REC" 2>/dev/null) =~ ^(completed|complete|success|succeeded)$ \
        && -n $post_p && $post_p != "$pre_p" ]]; then
    return 0
  fi
  PATCH_ERR=$(jq -r '.error // .message // empty' <<<"$PATCH_REC" 2>/dev/null)
  [[ -n $PATCH_ERR ]] || PATCH_ERR="status '$(jq -r '.status // "unknown"' <<<"$PATCH_REC" 2>/dev/null)'"
  [[ -n $post_p && $post_p == "$pre_p" ]] && PATCH_ERR+=", and $pref was not rebuilt"
  return 1
}
pkgs_note() { jq -r '.packagesupdated // empty | "\(.) package(s) updated"' <<<"$PATCH_REC" 2>/dev/null; }
fx_note() { if [[ $1 == '?' ]]; then echo "an unknown number of fixable vulns"; else echo "$1 fixable vuln(s)"; fi; }

# plain update of CONTS; records the outcome
upgrade_and_record() {  # eid en img inf conts note [status-if-ok]
  upgrade_conts "$1" "$2" "$3" "$5"
  if [[ -n $UP_ERRS ]]; then record fail "$2" "$3" "$UP_ERRS${6:+ ($6)}"
  else record "${7:-ok}" "$2" "$3" "updated ($4) — $UP_OK project/container(s)${6:+; $6}"; fi
}

apply_regular() {  # eid en img inf conts
  local eid=$1 en=$2 img=$3 inf=${4% (will *} conts=$5 pre new pref fx pc sa
  pref=$(patched_ref_of "$img") || pref=""
  pc=$(projects_of "$conts")
  # Only compose services can be pointed at a -patched tag; everything else updates as before.
  if ((!AUTO_PATCH)) || [[ -z $API_SCOPE || -z $pref || -z $pc ]] || is_arcane "$img"; then
    upgrade_and_record "$eid" "$en" "$img" "$inf" "$conts"; return
  fi

  pre=$(image_id "$eid" "$img")
  if ! spin "[$en] pulling $img…" cli --agent "$eid" images pull "$img"; then
    upgrade_and_record "$eid" "$en" "$img" "$inf" "$conts" "pull for vuln scan failed, not scanned" warn; return
  fi
  new=$(image_id "$eid" "$img")
  [[ -n $new && $new != "$pre" ]] || info "[$en] $img: pull didn't change the local image; scanning it anyway"

  scan_fixable "$eid" "$en" "$img" "$new"; fx=$SCAN_FX
  if [[ $fx == 0 ]]; then
    upgrade_and_record "$eid" "$en" "$img" "$inf" "$conts" "scan: no fixable OS vulns${PATCH_SEVERITY:+ ($PATCH_SEVERITY)}"; return
  fi

  if ! run_patch "$eid" "$en" "$img" "$new" "$pref"; then
    upgrade_and_record "$eid" "$en" "$img" "$inf" "$conts" \
      "$(fx_note "$fx") but patch failed: ${PATCH_ERR:0:160} — running UNPATCHED" warn
    return
  fi
  if [[ $(jq -r '.packagesupdated // ""' <<<"$PATCH_REC" 2>/dev/null) == 0 ]]; then
    upgrade_and_record "$eid" "$en" "$img" "$inf" "$conts" "Copacetic found nothing to update, kept unpatched"; return
  fi

  # patched: point compose projects at the -patched tag; standalone + unswitchable → plain update
  local note; note=$(pkgs_note)
  switch_projects "$eid" "$en" "$img" patch "$conts" "updated ($inf), patched $(fx_note "$fx")${note:+ ($note)}"
  sa=$(conts_in "$conts" "")
  [[ -n $SWITCH_FAILED$sa ]] && upgrade_and_record "$eid" "$en" "$img" "$inf" "${SWITCH_FAILED}${SWITCH_FAILED:+${sa:+;}}$sa" \
    "these run UNPATCHED (standalone or compose not switchable)" warn
}

redeploy_projects() {  # eid en img conts label  (img = the -patched ref the containers should run)
  local eid=$1 en=$2 img=$3 conts=$4 label=$5 pid p want sa
  want=$(image_id "$eid" "$img")
  while read -r pid; do
    [[ -n $pid ]] || continue
    p=$(pname "$eid" "$pid"); p=${p:-$pid}
    queue_deploy "$eid" "$en" "$pid" "$p" "$img" "$want" "$(conts_in "$conts" "$pid")" redeploy \
      ok "$label; redeployed $p" "$label; redeploy of $p failed: "
  done < <(projects_of "$conts")
  sa=$(standalone_of "$conts" | paste -sd' ' -)
  [[ -n $sa ]] && record warn "$en" "$img" "standalone container(s) not redeployed, do by hand: $sa"
  return 0
}

apply_patched() {  # eid en img up inf conts
  local eid=$1 en=$2 img=$3 up=$4 inf=${5% (will *} conts=$6 pre_up new_up fx sa
  if [[ -z $API_SCOPE ]]; then record fail "$en" "$img" "upstream has an update, but the patch API wasn't found — patch by hand"; return; fi
  pre_up=$(image_id "$eid" "$up")
  if ! spin "[$en] pulling $up…" cli --agent "$eid" images pull "$up"; then
    record fail "$en" "$img" "pull of $up failed: $(tail -n1 <<<"$SPIN_OUT" | cut -c1-160)"; return
  fi
  new_up=$(image_id "$eid" "$up")
  [[ -n $new_up ]] || { record fail "$en" "$img" "pulled $up but can't find it in Arcane"; return; }
  # Nothing new pulled (or upstream wasn't local, so we can't tell from the pull): decide
  # from patch history whether -patched already holds this upstream image.
  if [[ $new_up == "$pre_up" || -z $pre_up ]]; then
    local tag stale pf; tag=$(image_id "$eid" "$img"); pf=$(patched_from "$eid" "$img" "$new_up")
    if [[ $pf == yes || ( $pf == unknown && -n $pre_up ) ]]; then
      stale=$(stale_conts "$eid" "$conts" "$tag" | paste -sd' ' -)
      if [[ -n $stale ]]; then redeploy_projects "$eid" "$en" "$img" "$conts" "-$PATCH_SUFFIX image was built but not running ($stale)"
      else record skip "$en" "$img" "pulled $up: no new upstream image"; fi
      return
    fi
    [[ $pf == no ]] && info "[$en] -$PATCH_SUFFIX was built from an older $up; re-patching"
  fi

  scan_fixable "$eid" "$en" "$up" "$new_up"; fx=$SCAN_FX
  if ((AUTO_PATCH)) && [[ $fx == 0 && -n $(projects_of "$conts") ]]; then
    # nothing left to patch: run the plain upstream image (next run treats it as regular again)
    switch_projects "$eid" "$en" "$img" unpatch "$conts" \
      "new upstream ($inf) has no fixable OS vulns${PATCH_SEVERITY:+ ($PATCH_SEVERITY)}, patch not needed"
    sa=$(standalone_of "$conts" | paste -sd' ' -)
    [[ -n $SWITCH_FAILED || -z $sa ]] || record warn "$en" "$img" "standalone container(s) not touched, do by hand: $sa"
    [[ -z $SWITCH_FAILED ]] && return
    info "[$en] couldn't switch every project back to $up; patching for the rest"
    conts=$SWITCH_FAILED
  fi

  if run_patch "$eid" "$en" "$up" "$new_up" "$img"; then
    local note; note=$(pkgs_note)
    redeploy_projects "$eid" "$en" "$img" "$conts" "patched new upstream ($inf${note:+; $note})"
    return
  fi

  record fail "$en" "$img" "patch failed: ${PATCH_ERR:0:200}"
  [[ $FALLBACK == never ]] && return
  local ps; ps=$(projects_of "$conts" | while read -r id; do pname "$eid" "$id"; done | paste -sd, -)
  [[ -n $ps ]] || return
  if ((ASSUME_YES)) || gum confirm "Patch of $up failed. Switch [$ps] on $en to unpatched $up and redeploy?"; then
    switch_projects "$eid" "$en" "$img" unpatch "$conts" "patch failed → now running UNPATCHED $up" warn
  else
    record skip "$en" "$img" "left on old patched image (you declined fallback)"
  fi
}

is_arcane() { [[ $1 =~ getarcaneapp/(manager|arcane)|ofkm/arcane ]]; }

# regular first, patched second, Arcane's own image dead last
for pass in regular patched self; do
  for i in "${SELECTED[@]}"; do
    IFS=$'\t' read -r eid en kind img up inf conts <<<"${ROWS[i]}"
    if is_arcane "$img"; then [[ $pass == self ]] || continue
    else [[ $pass == "$kind" ]] || continue; fi
    [[ -n ${PROJ_CACHE[$eid]:-} ]] || PROJ_CACHE[$eid]=$(acli_json --agent "$eid" projects list --all 2>/dev/null || echo '[]')
    [[ $pass == self ]] && warn "Updating Arcane itself ($img) — the connection may drop; check the UI afterwards."
    case $kind in
      regular) apply_regular "$eid" "$en" "$img" "$inf" "$conts" ;;
      patched) apply_patched "$eid" "$en" "$img" "$up" "$inf" "$conts" ;;
    esac
  done
  # one deploy per project with queued changes; regular + patched changes share it
  [[ $pass == regular ]] || flush_deploys
done

summary
grep -q '^fail' "$RESULTS" && exit 2
exit 0
