#!/bin/sh
set -euo pipefail

LEAD='TRIGGERS-START'
TAIL='TRIGGERS-END'

SCALERS_FILE="pkg/scaling/scalers_builder.go"
SCALERS_CONFIG_FILE="pkg/scalers/scalersconfig/scalersconfig.go"
CURRENT=$(awk -v lead="${LEAD}" -v tail="${TAIL}" '
  NR == FNR {
    if ($2 == "=" && $3 ~ /^"/) constants["scalersconfig." $1] = $3
    next
  }
  index($0, lead) { inTriggers = 1; next }
  index($0, tail) { inTriggers = 0; next }
  inTriggers && $1 == "case" {
    name = $2
    sub(/:$/, "", name)
    if (name in constants) name = constants[name]
    if (name !~ /^"[^"]+"$/) {
      print "Cannot resolve scaler type: " name > "/dev/stderr"
      exit 1
    }
    gsub(/"/, "", name)
    print name
  }
' "${SCALERS_CONFIG_FILE}" "${SCALERS_FILE}")
[ -n "${CURRENT}" ]
SORTED=$(printf '%s\n' "${CURRENT}" | LC_ALL=C sort)

if [[ "${CURRENT}" == "${SORTED}" ]]; then
  echo "Scalers are sorted in ${SCALERS_FILE}"
  exit 0
else
  echo "Scalers are not sorted alphabetical in ${SCALERS_FILE}"
  exit 1
fi
