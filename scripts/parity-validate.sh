#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
Usage:
  scripts/parity-validate.sh [--case NAME] [--keep-temp]

Options:
  --case NAME   Run a named fixture case. May be repeated.
                Use "all" to run every case. Default: all.
  --list        List available cases.
  --keep-temp   Keep temp output directories after successful runs.
  -h, --help    Show help.

Cases:
  Cases are listed in scripts/parity-fixtures/test-cases.tsv.
  The TSV is simple tab-delimited text, not quoted CSV.
  Tabs are separators and are not allowed inside fields.
  Columns:
    case_name, type, source_ref, target_ref, go_package, go_test,
    python_runner, go_runner, input_json, contract, behavior, notes

Environment:
  PARITY_TAGGED_GO  Go executable or launcher for tagged test batches. Defaults to go.
  PARITY_LIVEKIT_AGENTS_DIR  Override the pinned LiveKit Agents source directory for Python JSON scenarios.

Case types:
  go-test        Runs one Go test as target-side regression evidence.
                 Multiple selected go-test cases in the same package are
                 batched into one go test process, then each selected test is
                 still asserted from normalized output.
  symbol-report  Runs a unique Layer 1 symbol-report golden fixture.
  cross-runtime  Runs Python reference and Go target runners with the same
                 input JSON and compares normalized JSON envelopes:
                 {"contract":"<contract>","events":[...]}.
  json-scenario  Runs generic Python and Go scenario runners against one
                 scenario JSON file from input_json, normalizes ignored fields,
                 and compares outputs with the scenario compare_mode.
EOF
}

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REPO_TEMP_ENV_FORCE=1
source "$REPO_ROOT/scripts/repo-temp-env.sh"
FIXTURE_ROOT="$REPO_ROOT/scripts/parity-fixtures"
TEST_CASES_FILE="${PARITY_TEST_CASES_FILE:-$REPO_ROOT/scripts/parity-fixtures/test-cases.tsv}"
EXPECTED_MANIFEST_HEADER=$'case_name\ttype\tsource_ref\ttarget_ref\tgo_package\tgo_test\tpython_runner\tgo_runner\tinput_json\tcontract\tbehavior\tnotes'
LIVEKIT_SCENARIO_REVISION=62929fc0682ead75c9cd49f35354c3b2bea4d953
KEEP_TEMP=0
LIST_ONLY=0
declare -a REQUESTED_CASES=()
declare -A CASE_ROWS=()

while (($#)); do
  case "$1" in
    --case)
      REQUESTED_CASES+=("${2:-}")
      shift 2
      ;;
    --list)
      LIST_ONLY=1
      shift
      ;;
    --keep-temp)
      KEEP_TEMP=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if (( ${#REQUESTED_CASES[@]} == 0 )); then
  REQUESTED_CASES=("all")
fi

resolve_cases() {
  local requested selected=()
  for requested in "${REQUESTED_CASES[@]}"; do
    case "$requested" in
      all)
        while IFS= read -r case_name; do
          selected+=("$case_name")
        done < <(list_cases)
        ;;
      "")
        echo "Error: --case requires a name." >&2
        return 2
        ;;
      *)
        if case_exists "$requested"; then
          selected+=("$requested")
        else
          echo "Error: unknown case: $requested" >&2
          echo "Available cases:" >&2
          list_cases | sed 's/^/  /' >&2
          return 2
        fi
        ;;
    esac
  done
  printf '%s\n' "${selected[@]}"
}

list_cases() {
  test_case_names
}

case_exists() {
  local case_name="$1"
  [[ -n "$(test_case_row "$case_name")" ]]
}

normalize_common() {
  local input="$1" output="$2" tmpdir="$3"
  sed -E \
    -e "s#${REPO_ROOT//\#/\\#}#<repo>#g" \
    -e "s#${tmpdir//\#/\\#}#<tmp>#g" \
    -e 's#[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.+-]+Z?#<timestamp>#g' \
    -e 's#[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}#<uuid>#g' \
    -e 's#/tmp/[^[:space:]]+#<tmp-path>#g' \
    -e 's#[[:space:]]+$##' \
    "$input" > "$output"
}

normalize_case() {
  local case_name="$1" input="$2" output="$3" tmpdir="$4"
  local common="$tmpdir/actual.common"
  normalize_common "$input" "$common" "$tmpdir"

  case "$case_name" in
    pull-basic)
      cp "$common" "$output"
      ;;
    *)
      sed -E \
        -e 's/[[:space:]]+/ /g' \
        -e 's/\([0-9.]+s\)/(<duration>)/g' \
        -e 's/ [0-9.]+s$/ <duration>/' \
        "$common" > "$output"
      ;;
  esac
}

test_case_names() {
  [[ -f "$TEST_CASES_FILE" ]] || return 0
  awk -F '\t' 'NR > 1 && $1 != "" { print $1 }' "$TEST_CASES_FILE"
}

test_case_row() {
  local case_name="$1"
  printf '%s\n' "${CASE_ROWS[$case_name]:-}"
}

validate_manifest_schema() {
  local header
  if [[ ! -f "$TEST_CASES_FILE" ]]; then
    echo "Missing manifest: $TEST_CASES_FILE" >&2
    return 2
  fi
  IFS= read -r header < "$TEST_CASES_FILE"
  if [[ "$header" != "$EXPECTED_MANIFEST_HEADER" ]]; then
    echo "Invalid manifest header in $TEST_CASES_FILE" >&2
    echo "Expected: $EXPECTED_MANIFEST_HEADER" >&2
    echo "Actual:   $header" >&2
    return 2
  fi
  if ! awk -F '\t' 'NR > 1 && NF != 12 { printf "line %d has %d columns, want 12. Tabs are not allowed inside manifest fields.\n", NR, NF; exit 1 }' "$TEST_CASES_FILE" >&2; then
    echo "Invalid manifest row in $TEST_CASES_FILE" >&2
    return 2
  fi
}

case_field() {
  local case_name="$1" field_number="$2" field index
  field="${CASE_ROWS[$case_name]:-}"
  for ((index = 1; index < field_number; index++)); do
    field="${field#*$'\t'}"
  done
  printf '%s\n' "${field%%$'\t'*}"
}

module_path() {
  awk '$1 == "module" { print $2; exit }' "$REPO_ROOT/go.mod"
}

go_package_import_path() {
  local go_package="$1"
  case "$go_package" in
    ./*)
      printf '%s/%s\n' "$(module_path)" "${go_package#./}"
      ;;
    *)
      printf '%s\n' "$go_package"
      ;;
  esac
}

go_test_tags_for_case() {
  local case_name="$1" input_json
  input_json="$(case_field "$case_name" 9)"
  if [[ -z "$input_json" || "$input_json" != "{"* ]]; then
    return 0
  fi
  python3 - "$input_json" <<'PY'
import json
import sys

try:
    data = json.loads(sys.argv[1])
except json.JSONDecodeError:
    sys.exit(0)
tags = data.get("go_tags")
if isinstance(tags, str):
    print(tags)
elif isinstance(tags, list):
    print(",".join(str(tag) for tag in tags if str(tag)))
PY
}

run_go_test_manifest_case() {
  local case_name="$1" tmpdir="$2"
  local row case_type source_ref target_ref go_package test_name contract behavior tags expected_package actual_norm
  row="$(test_case_row "$case_name")"
  if [[ -z "$row" ]]; then
    echo "[$case_name] missing manifest row in $TEST_CASES_FILE" >&2
    return 2
  fi
  case_type="$(case_field "$case_name" 2)"
  source_ref="$(case_field "$case_name" 3)"
  target_ref="$(case_field "$case_name" 4)"
  go_package="$(case_field "$case_name" 5)"
  test_name="$(case_field "$case_name" 6)"
  contract="$(case_field "$case_name" 10)"
  behavior="$(case_field "$case_name" 11)"
  if [[ "$case_type" != "go-test" ]]; then
    echo "[$case_name] manifest row type = $case_type, want go-test" >&2
    return 2
  fi
  if [[ -z "$source_ref" || -z "$target_ref" || -z "$go_package" || -z "$test_name" || -z "$contract" || -z "$behavior" ]]; then
    echo "[$case_name] manifest row must set source_ref, target_ref, go_package, go_test, contract, and behavior" >&2
    return 2
  fi
  tags="$(go_test_tags_for_case "$case_name")"

  if ! (
    cd "$REPO_ROOT"
    if [[ -n "$tags" ]]; then
      GOCACHE="${GOCACHE:-$REPO_ROOT/.tmp/gocache}" "${PARITY_TAGGED_GO:-go}" test -tags "$tags" "$go_package" -run "^$test_name$" -count=1 -v
    else
      GOCACHE="${GOCACHE:-$REPO_ROOT/.tmp/gocache}" go test "$go_package" -run "^$test_name$" -count=1 -v
    fi
  ) > "$tmpdir/actual.raw" 2>&1; then
    :
  fi

  actual_norm="$tmpdir/actual.normalized"
  normalize_case "$case_name" "$tmpdir/actual.raw" "$actual_norm" "$tmpdir"
  expected_package="$(go_package_import_path "$go_package")"
  assert_go_test_pass_output "$case_name" "$actual_norm" "$test_name" "$expected_package" "$tmpdir/actual.raw"
}

materialize_input_json() {
  local input_json="$1" tmpdir="$2" output="$3"
  if [[ "$input_json" == "{"* || "$input_json" == "["* ]]; then
    printf '%s\n' "$input_json" > "$output"
    return 0
  fi
  if [[ "$input_json" == /* ]]; then
    cp "$input_json" "$output"
    return 0
  fi
  if [[ -f "$REPO_ROOT/$input_json" ]]; then
    cp "$REPO_ROOT/$input_json" "$output"
    return 0
  fi
  echo "input_json is neither inline JSON nor an existing file: $input_json" >&2
  return 2
}

run_json_runner() {
  local case_name="$1" runtime="$2" runner="$3" input_path="$4" stdout_path="$5" stderr_path="$6"
  local -a command=()
  read -r -a command <<< "$runner"
  if (( ${#command[@]} == 0 )); then
    echo "[$case_name] empty $runtime runner command" >&2
    return 2
  fi
  if [[ "$runner" == 'python3 scripts/parity-runners/python-scenario.py' && -z "${PARITY_LIVEKIT_AGENTS_DIR:-}" ]]; then
    # Share one immutable source snapshot across all generic Python scenarios.
    local source_path=livekit-agents/livekit/agents
    if ! git -C "$REPO_ROOT/refs/agents" archive "$LIVEKIT_SCENARIO_REVISION" "$source_path" |
      tar -xf - -C "$run_tmp"; then
      echo "[$case_name] cannot read LiveKit Agents $LIVEKIT_SCENARIO_REVISION from refs/agents" >&2
      return 1
    fi
    export PARITY_LIVEKIT_AGENTS_DIR="$run_tmp/$source_path"
  elif [[ "$runner" == 'go run ./scripts/parity-runners/go-scenario' ]]; then
    if [[ ! -x "$run_tmp/go-scenario" ]]; then
      (cd "$REPO_ROOT" && go build -o "$run_tmp/go-scenario" ./scripts/parity-runners/go-scenario) || return
    fi
    command=("$run_tmp/go-scenario")
  fi
  mkdir -p "$REPO_ROOT/.tmp/gocache"
  if ! (
    cd "$REPO_ROOT"
    GOCACHE="${GOCACHE:-$REPO_ROOT/.tmp/gocache}" "${command[@]}" "$input_path"
  ) > "$stdout_path" 2> "$stderr_path"; then
    echo "[$case_name] $runtime runner failed: $runner" >&2
    echo "[$case_name] $runtime stderr:" >&2
    cat "$stderr_path" >&2
    echo "[$case_name] $runtime stdout:" >&2
    cat "$stdout_path" >&2
    return 1
  fi
}

normalize_json_envelope() {
  local case_name="$1" runtime="$2" input="$3" output="$4" contract="$5"
  if ! python3 - "$input" "$output" "$contract" <<'PY'
import json
import sys

input_path, output_path, expected_contract = sys.argv[1:4]
with open(input_path, "r", encoding="utf-8") as file:
    data = json.load(file)

if not isinstance(data, dict):
    raise SystemExit("output JSON must be an object")
if data.get("contract") != expected_contract:
    raise SystemExit(
        f"contract = {data.get('contract')!r}, want {expected_contract!r}"
    )
events = data.get("events")
if not isinstance(events, list):
    raise SystemExit("events must be a list")

with open(output_path, "w", encoding="utf-8") as file:
    json.dump(data, file, sort_keys=True, separators=(",", ":"))
    file.write("\n")
PY
  then
    echo "[$case_name] $runtime runner did not emit a valid JSON envelope for contract $contract" >&2
    echo "[$case_name] $runtime raw output:" >&2
    cat "$input" >&2
    return 1
  fi
}

normalize_scenario_json_output() {
  local case_name="$1" runtime="$2" scenario_path="$3" input="$4" output="$5"
  if ! python3 - "$scenario_path" "$input" "$output" <<'PY'
import json
import sys

scenario_path, input_path, output_path = sys.argv[1:4]
with open(scenario_path, "r", encoding="utf-8") as file:
    scenario = json.load(file)
if not isinstance(scenario, dict):
    raise SystemExit("scenario JSON must be an object")
name = scenario.get("name")
if not isinstance(name, str) or not name:
    raise SystemExit("scenario name is required")
if scenario.get("case_type") != "cross-runtime":
    raise SystemExit(f"[{name}] case_type must be cross-runtime")
if scenario.get("compare_mode") != "json_equal":
    raise SystemExit(f"[{name}] unsupported compare_mode {scenario.get('compare_mode')!r}")
ignored_fields = scenario.get("ignored_fields", [])
if not isinstance(ignored_fields, list) or not all(isinstance(field, str) for field in ignored_fields):
    raise SystemExit(f"[{name}] ignored_fields must be a list of strings")
ignored = set(ignored_fields)

with open(input_path, "r", encoding="utf-8") as file:
    data = json.load(file)

def scrub(value):
    if isinstance(value, dict):
        return {key: scrub(child) for key, child in value.items() if key not in ignored}
    if isinstance(value, list):
        return [scrub(child) for child in value]
    return value

with open(output_path, "w", encoding="utf-8") as file:
    json.dump(scrub(data), file, sort_keys=True, separators=(",", ":"))
    file.write("\n")
PY
  then
    echo "[$case_name] $runtime runner did not emit valid scenario JSON" >&2
    echo "[$case_name] scenario: $scenario_path" >&2
    echo "[$case_name] $runtime raw output:" >&2
    cat "$input" >&2
    return 1
  fi
}

run_cross_runtime_manifest_case() {
  local case_name="$1" tmpdir="$2"
  local source_ref target_ref python_runner go_runner input_json contract behavior input_path
  local python_raw python_err python_norm go_raw go_err go_norm diff_path
  source_ref="$(case_field "$case_name" 3)"
  target_ref="$(case_field "$case_name" 4)"
  python_runner="$(case_field "$case_name" 7)"
  go_runner="$(case_field "$case_name" 8)"
  input_json="$(case_field "$case_name" 9)"
  contract="$(case_field "$case_name" 10)"
  behavior="$(case_field "$case_name" 11)"

  if [[ -z "$source_ref" || -z "$target_ref" || -z "$python_runner" || -z "$go_runner" || -z "$input_json" || -z "$contract" || -z "$behavior" ]]; then
    echo "[$case_name] cross-runtime rows must set source_ref, target_ref, python_runner, go_runner, input_json, contract, and behavior" >&2
    return 2
  fi

  input_path="$tmpdir/input.json"
  materialize_input_json "$input_json" "$tmpdir" "$input_path" || return

  python_raw="$tmpdir/python.raw.json"
  python_err="$tmpdir/python.stderr"
  python_norm="$tmpdir/python.normalized.json"
  go_raw="$tmpdir/go.raw.json"
  go_err="$tmpdir/go.stderr"
  go_norm="$tmpdir/go.normalized.json"
  diff_path="$tmpdir/cross-runtime.diff"

  run_json_runner "$case_name" "python" "$python_runner" "$input_path" "$python_raw" "$python_err" || return
  run_json_runner "$case_name" "go" "$go_runner" "$input_path" "$go_raw" "$go_err" || return
  normalize_json_envelope "$case_name" "python" "$python_raw" "$python_norm" "$contract" || return
  normalize_json_envelope "$case_name" "go" "$go_raw" "$go_norm" "$contract" || return

  if ! diff -u "$python_norm" "$go_norm" > "$diff_path"; then
    echo "[$case_name] cross-runtime JSON output differs for contract $contract." >&2
    echo "[$case_name] Python runner: $python_runner" >&2
    echo "[$case_name] Go runner: $go_runner" >&2
    echo "[$case_name] Python raw output:" >&2
    cat "$python_raw" >&2
    echo "[$case_name] Go raw output:" >&2
    cat "$go_raw" >&2
    echo "[$case_name] normalized diff:" >&2
    cat "$diff_path" >&2
    return 1
  fi
}

run_json_scenario_manifest_case() {
  local case_name="$1" tmpdir="$2"
  local source_ref target_ref python_runner go_runner input_json contract behavior scenario_path
  local scenario_name python_raw python_err python_norm go_raw go_err go_norm diff_path
  source_ref="$(case_field "$case_name" 3)"
  target_ref="$(case_field "$case_name" 4)"
  python_runner="$(case_field "$case_name" 7)"
  go_runner="$(case_field "$case_name" 8)"
  input_json="$(case_field "$case_name" 9)"
  contract="$(case_field "$case_name" 10)"
  behavior="$(case_field "$case_name" 11)"

  if [[ -z "$source_ref" || -z "$target_ref" || -z "$python_runner" || -z "$go_runner" || -z "$input_json" || -z "$contract" || -z "$behavior" ]]; then
    echo "[$case_name] json-scenario rows must set source_ref, target_ref, python_runner, go_runner, input_json, contract, and behavior" >&2
    return 2
  fi

  scenario_path="$tmpdir/scenario.json"
  materialize_input_json "$input_json" "$tmpdir" "$scenario_path" || return
  scenario_name="$(python3 - "$scenario_path" <<'PY'
import json
import sys
with open(sys.argv[1], "r", encoding="utf-8") as file:
    data = json.load(file)
print(data.get("name", ""))
PY
)"
  if [[ -z "$scenario_name" ]]; then
    echo "[$case_name] scenario name is required in $input_json" >&2
    return 2
  fi

  python_raw="$tmpdir/python.raw.json"
  python_err="$tmpdir/python.stderr"
  python_norm="$tmpdir/python.normalized.json"
  go_raw="$tmpdir/go.raw.json"
  go_err="$tmpdir/go.stderr"
  go_norm="$tmpdir/go.normalized.json"
  diff_path="$tmpdir/json-scenario.diff"

  run_json_runner "$case_name" "python" "$python_runner" "$scenario_path" "$python_raw" "$python_err" || return
  run_json_runner "$case_name" "go" "$go_runner" "$scenario_path" "$go_raw" "$go_err" || return
  normalize_scenario_json_output "$case_name" "python" "$scenario_path" "$python_raw" "$python_norm" || return
  normalize_scenario_json_output "$case_name" "go" "$scenario_path" "$go_raw" "$go_norm" || return

  if ! diff -u "$python_norm" "$go_norm" > "$diff_path"; then
    echo "[$case_name] JSON scenario output differs for scenario $scenario_name." >&2
    echo "[$case_name] Python runner: $python_runner" >&2
    echo "[$case_name] Go runner: $go_runner" >&2
    echo "[$case_name] Python stderr:" >&2
    cat "$python_err" >&2
    echo "[$case_name] Go stderr:" >&2
    cat "$go_err" >&2
    echo "[$case_name] normalized JSON diff:" >&2
    cat "$diff_path" >&2
    return 1
  fi
}

assert_go_test_pass_output() {
  local case_name="$1" output="$2" test_name="$3" expected_package="$4" raw_output="$5"
  local failures=()

  grep -Fqx -- "=== RUN $test_name" "$output" || failures+=("missing === RUN $test_name")
  grep -Fqx -- "--- PASS: $test_name (<duration>)" "$output" || failures+=("missing --- PASS: $test_name (<duration>)")
  grep -Fqx -- "PASS" "$output" || failures+=("missing final PASS")
  grep -Fqx -- "ok $expected_package <duration>" "$output" || failures+=("missing package result: ok $expected_package <duration>")

  if (( ${#failures[@]} > 0 )); then
    echo "[$case_name] Go test output failed normalized assertions:" >&2
    printf '  - %s\n' "${failures[@]}" >&2
    echo "Captured output:" >&2
    cat "$raw_output" >&2
    return 1
  fi
}

escape_extended_regex() {
  sed -E 's/[][(){}.^$*+?|\\]/\\&/g' <<<"$1"
}

run_go_test_manifest_cases() {
  local go_package="$1" tags="$2" tmpdir="$3"
  shift 3
  local case_name case_type source_ref target_ref test_name contract behavior expected_package actual_norm
  local regex="" escaped

  if (( $# == 0 )); then
    return 0
  fi

  for case_name in "$@"; do
    case_type="$(case_field "$case_name" 2)"
    source_ref="$(case_field "$case_name" 3)"
    target_ref="$(case_field "$case_name" 4)"
    test_name="$(case_field "$case_name" 6)"
    contract="$(case_field "$case_name" 10)"
    behavior="$(case_field "$case_name" 11)"
    if [[ "$case_type" != "go-test" ]]; then
      echo "[$case_name] manifest row type = $case_type, want go-test" >&2
      return 2
    fi
    if [[ -z "$source_ref" || -z "$target_ref" || -z "$go_package" || -z "$test_name" || -z "$contract" || -z "$behavior" ]]; then
      echo "[$case_name] manifest row must set source_ref, target_ref, go_package, go_test, contract, and behavior" >&2
      return 2
    fi
    escaped="$(escape_extended_regex "$test_name")"
    if [[ -z "$regex" ]]; then
      regex="$escaped"
    else
      regex="$regex|$escaped"
    fi
  done

  if ! (
    cd "$REPO_ROOT"
    if [[ -n "$tags" ]]; then
      GOCACHE="${GOCACHE:-$REPO_ROOT/.tmp/gocache}" "${PARITY_TAGGED_GO:-go}" test -tags "$tags" "$go_package" -run "^($regex)$" -count=1 -v
    else
      GOCACHE="${GOCACHE:-$REPO_ROOT/.tmp/gocache}" go test "$go_package" -run "^($regex)$" -count=1 -v
    fi
  ) > "$tmpdir/actual.raw" 2>&1; then
    :
  fi

  actual_norm="$tmpdir/actual.normalized"
  normalize_case "go-test-batch" "$tmpdir/actual.raw" "$actual_norm" "$tmpdir"
  expected_package="$(go_package_import_path "$go_package")"
  for case_name in "$@"; do
    test_name="$(case_field "$case_name" 6)"
    assert_go_test_pass_output "$case_name" "$actual_norm" "$test_name" "$expected_package" "$tmpdir/actual.raw" || return
    echo "[$case_name] ok"
  done
}

run_symbol_report_case() {
  local case_name="$1" fixture_path="$2" tmpdir="$3"
  local case_dir="$FIXTURE_ROOT/$fixture_path"
  local source_dir="$tmpdir/source"
  local target_dir="$tmpdir/target"
  local source_report="$tmpdir/source.csv"
  local target_report="$tmpdir/target.csv"

  if [[ -z "$fixture_path" || ! -d "$case_dir" ]]; then
    echo "[$case_name] missing symbol-report fixture directory: $case_dir" >&2
    return 2
  fi

  cp -R "$case_dir/source" "$source_dir"
  mkdir -p "$target_dir"
  while IFS= read -r -d '' fixture; do
    local rel="${fixture#$case_dir/target/}"
    local out="$target_dir/${rel%.fixture}"
    mkdir -p "$(dirname "$out")"
    cp "$fixture" "$out"
  done < <(find "$case_dir/target" -type f -name '*.go.fixture' -print0 | LC_ALL=C sort -z)

  "$REPO_ROOT/scripts/parity-check.sh" \
    --source-dir "$source_dir" \
    --target-dir "$target_dir" \
    --source-lang python \
    --target-lang go \
    --map-file "$case_dir/map.txt" \
    --report source \
    --output "$source_report" > "$tmpdir/source.stdout" 2> "$tmpdir/source.stderr"

  "$REPO_ROOT/scripts/parity-check.sh" \
    --source-dir "$source_dir" \
    --target-dir "$target_dir" \
    --source-lang python \
    --target-lang go \
    --map-file "$case_dir/map.txt" \
    --report target \
    --output "$target_report" > "$tmpdir/target.stdout" 2> "$tmpdir/target.stderr"

  {
    printf '# source-report\n'
    cat "$source_report"
    printf '# target-report\n'
    cat "$target_report"
  } > "$tmpdir/actual.raw"
}

run_case() {
  local case_name="$1"
  local row case_type target_ref case_dir tmpdir expected actual_norm expected_norm
  row="$(test_case_row "$case_name")"
  if [[ -z "$row" ]]; then
    echo "[$case_name] missing manifest row in $TEST_CASES_FILE" >&2
    return 2
  fi
  case_type="$(case_field "$case_name" 2)"
  target_ref="$(case_field "$case_name" 4)"
  case_dir="$FIXTURE_ROOT/$target_ref"
  tmpdir="$(mktemp -d "${TMPDIR:-/tmp}/parity-validate.${case_name}.XXXXXX")"
  expected="$case_dir/expected.txt"
  actual_norm="$tmpdir/actual.normalized"
  expected_norm="$tmpdir/expected.normalized"

  case "$case_type" in
    go-test)
      if ! run_go_test_manifest_case "$case_name" "$tmpdir"; then
        echo "Temp dir: $tmpdir" >&2
        return 1
      fi
      ;;
    symbol-report)
      if [[ -z "$target_ref" ]]; then
        echo "[$case_name] manifest row must set target_ref to the fixture path" >&2
        return 2
      fi
      if [[ ! -f "$expected" ]]; then
        echo "[$case_name] missing expected output: $expected" >&2
        return 1
      fi

      if ! run_symbol_report_case "$case_name" "$target_ref" "$tmpdir"; then
        echo "Temp dir: $tmpdir" >&2
        return 1
      fi
      normalize_case "$case_name" "$tmpdir/actual.raw" "$actual_norm" "$tmpdir"
      normalize_common "$expected" "$expected_norm" "$tmpdir"

      if ! diff -u "$expected_norm" "$actual_norm" > "$tmpdir/diff.txt"; then
        echo "[$case_name] fixture output differs from golden." >&2
        echo "Temp dir: $tmpdir" >&2
        cat "$tmpdir/diff.txt" >&2
        return 1
      fi
      ;;
    cross-runtime)
      if ! run_cross_runtime_manifest_case "$case_name" "$tmpdir"; then
        echo "Temp dir: $tmpdir" >&2
        return 1
      fi
      ;;
    json-scenario)
      if ! run_json_scenario_manifest_case "$case_name" "$tmpdir"; then
        echo "Temp dir: $tmpdir" >&2
        return 1
      fi
      ;;
    *)
      echo "[$case_name] unsupported case_type: $case_type" >&2
      return 2
      ;;
  esac

  echo "[$case_name] ok"
  if (( KEEP_TEMP == 0 )); then
    rm -rf "$tmpdir"
  else
    echo "[$case_name] temp dir: $tmpdir"
  fi
}

main() {
  local case_name case_type go_package tags group_key failed=0
  local row run_tmp cases_file
  local -a go_groups=() other_cases=()
  declare -A go_group_seen=()
  declare -A go_group_packages=()
  declare -A go_group_tags=()
  declare -A go_group_cases=()
  validate_manifest_schema || return
  if (( LIST_ONLY == 1 )); then
    list_cases
    return 0
  fi
  # Read the manifest once. Field lookups otherwise rescan it for every test.
  while IFS= read -r row; do
    case_name="${row%%$'\t'*}"
    [[ -n "$case_name" && -z "${CASE_ROWS[$case_name]:-}" ]] || continue
    CASE_ROWS[$case_name]="$row"
  done < <(tail -n +2 "$TEST_CASES_FILE")
  run_tmp="$(mktemp -d "${TMPDIR:-/tmp}/parity-validate.run.XXXXXX")"
  trap 'rm -rf -- "$run_tmp"' RETURN
  cases_file="$run_tmp/cases"
  if ! resolve_cases > "$cases_file"; then
    return 2
  fi
  while IFS= read -r case_name; do
    [[ -z "$case_name" ]] && continue
    case_type="$(case_field "$case_name" 2)"
    if [[ "$case_type" == "go-test" ]]; then
      go_package="$(case_field "$case_name" 5)"
      tags="$(go_test_tags_for_case "$case_name")"
      if [[ -z "$go_package" ]]; then
        echo "[$case_name] manifest row must set go_package" >&2
        failed=1
        continue
      fi
      group_key="${go_package}"$'\034'"${tags}"
      if [[ -z "${go_group_seen[$group_key]:-}" ]]; then
        go_groups+=("$group_key")
        go_group_seen[$group_key]=1
        go_group_packages[$group_key]="$go_package"
        go_group_tags[$group_key]="$tags"
      fi
      go_group_cases[$group_key]+="$case_name"$'\n'
    else
      other_cases+=("$case_name")
    fi
  done < "$cases_file"

  for group_key in "${go_groups[@]}"; do
    local tmpdir batch_cases=()
    go_package="${go_group_packages[$group_key]}"
    tags="${go_group_tags[$group_key]}"
    tmpdir="$(mktemp -d "${TMPDIR:-/tmp}/parity-validate.go-test.XXXXXX")"
    while IFS= read -r case_name; do
      [[ -z "$case_name" ]] && continue
      batch_cases+=("$case_name")
    done <<<"${go_group_cases[$group_key]}"
    if ! run_go_test_manifest_cases "$go_package" "$tags" "$tmpdir" "${batch_cases[@]}"; then
      echo "Temp dir: $tmpdir" >&2
      failed=1
    elif (( KEEP_TEMP == 0 )); then
      rm -rf "$tmpdir"
    else
      if [[ -n "$tags" ]]; then
        echo "[go-test:$go_package -tags $tags] temp dir: $tmpdir"
      else
        echo "[go-test:$go_package] temp dir: $tmpdir"
      fi
    fi
  done

  for case_name in "${other_cases[@]}"; do
    if ! run_case "$case_name"; then
      failed=1
    fi
  done
  return "$failed"
}

main
