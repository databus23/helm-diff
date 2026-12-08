#!/usr/bin/env bash
# Reproduction test for https://github.com/databus23/helm-diff/issues/1117
#
# Bug: --three-way-merge reports a field inside a custom resource's list
# element as removed when the live object carries it, neither release manifest
# renders it and the CRD does not default it, although the chart is unchanged.
#
# A JSON merge patch replaces a list whole, so the desired state the three-way
# merge builds from the new manifest loses every field the live list elements
# carry beyond it, and the dry-run patch carries the manifest's list. helm
# upgrade of a release it applies client-side sends that object no patch at
# all, so the fields stay and the same change is reported on every diff. A
# server-side upgrade does set the atomic list to the manifest's value, so for
# such a release the removal is real.
#
# The fields come from a CRD that defaulted them when the release was
# installed and was then changed to default nothing, which is how they end up
# on live objects that no chart renders.
#
# Scenarios (each prints its full diff output to the CI log):
#   A. client-side release, default mode
#   B. client-side release, --three-way-merge-mode server
#   C. client-side release, --three-way-merge-mode client
#   D. a field the chart sets inside a list element, edited outside the chart,
#      is still drift
#   E. (Helm 4) server-side release: the removal is reported, the upgrade
#      makes it, and the next diff is clean

set -euo pipefail

ISSUE=1117
# shellcheck source=lib.sh
source "$(dirname "$0")/lib.sh"

kubectl create namespace "$NS" 2>/dev/null || true

# expect_exit <scenario> <expected exit code> <helm diff args...> fails the
# test unless helm diff --detailed-exitcode exits with the expected code.
expect_exit() {
  local scenario="$1" want="$2"; shift 2
  local out="$WORK/${scenario// /_}.out"
  echo ""
  echo "===== helm diff $* [$scenario] ====="
  set +e
  helm diff upgrade --detailed-exitcode "$@" > "$out" 2>&1
  local rc="$?"
  set -e
  strip_ansi < "$out"
  echo "----- exit code: $rc -----"
  if [ "$rc" -ne "$want" ]; then
    echo "FAIL: scenario [$scenario] exited $rc, want $want"
    FAIL=1
  else
    echo "OK: scenario [$scenario] exited $want"
  fi
}

# crd default|none applies the Widget CRD: "default" has the API server default
# the list entries' mode and the map's size, "none" defaults nothing.
crd() {
  local mode='{type: string}' size='{type: string}'
  if [ "$1" = "default" ]; then
    mode='{type: string, default: Default}'
    size='{type: string, default: M}'
  fi
  kubectl apply -f - >/dev/null <<YAML
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: widgets.issue${ISSUE}.example.com
spec:
  group: issue${ISSUE}.example.com
  names: {kind: Widget, plural: widgets, singular: widget}
  scope: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
            properties:
              items:
                type: array
                items:
                  type: object
                  properties:
                    name: {type: string}
                    mode: ${mode}
              settings:
                type: object
                properties:
                  color: {type: string}
                  size: ${size}
YAML
  kubectl wait --for condition=established --timeout=60s "crd/widgets.issue${ISSUE}.example.com" >/dev/null
}

# mode_of <release> prints the mode of every list entry of the release's Widget.
mode_of() {
  kubectl get "widgets.issue${ISSUE}.example.com" "$1" -n "$NS" -o jsonpath='{.spec.items[*].mode}'
}

# Helm 4 installs server-side unless told otherwise; Helm 3 has no
# server-side apply.
CLIENT_SIDE=()
HELM4=false
if helm version --template '{{.Version}}' | grep -q '^v4\.'; then
  CLIENT_SIDE=(--server-side=false)
  HELM4=true
fi

chart "$WORK/chart" "apiVersion: issue${ISSUE}.example.com/v1
kind: Widget
metadata:
  name: {{ .Release.Name }}
spec:
  items:
  - name: a
  - name: b
  settings:
    color: blue
"

crd default
helm upgrade -i demo "$WORK/chart" -n "$NS" "${CLIENT_SIDE[@]}" >/dev/null
helm upgrade -i demo-drift "$WORK/chart" -n "$NS" "${CLIENT_SIDE[@]}" >/dev/null
if [ "$HELM4" = true ]; then
  helm upgrade -i demo-ssa "$WORK/chart" -n "$NS" --server-side=true >/dev/null
fi
crd none

if [ "$(mode_of demo)" != "Default Default" ]; then
  echo "FAIL: the CRD did not default the list entries; the premise of this test is wrong"
  FAIL=1
fi

###############################################################################
# Variants A-C: a client-side release whose list entries carry a field that
# neither manifest renders
###############################################################################
expect_exit "A three-way" 0 demo "$WORK/chart" -n "$NS" --three-way-merge
expect_exit "B three-way server" 0 demo "$WORK/chart" -n "$NS" --three-way-merge --three-way-merge-mode server
expect_exit "C three-way client" 0 demo "$WORK/chart" -n "$NS" --three-way-merge --three-way-merge-mode client

###############################################################################
# Variant D: a field the chart sets inside a list entry is edited outside the
# chart
###############################################################################
kubectl patch "widgets.issue${ISSUE}.example.com" demo-drift -n "$NS" --type=json \
  -p '[{"op": "replace", "path": "/spec/items/0/name", "value": "edited"}]' >/dev/null

expect_exit "D three-way drift" 2 demo-drift "$WORK/chart" -n "$NS" --three-way-merge
if ! strip_ansi < "$WORK/D_three-way_drift.out" | grep -Eq '^-.*name: edited' || strip_ansi < "$WORK/D_three-way_drift.out" | grep -Eq '^-.*mode:'; then
  echo "FAIL: scenario [D three-way drift] must report the edited name and nothing about mode"
  FAIL=1
fi

###############################################################################
# The client-side upgrade itself keeps the fields; this is the behavior the
# diffs above must agree with.
###############################################################################
helm upgrade demo "$WORK/chart" -n "$NS" "${CLIENT_SIDE[@]}" >/dev/null
if [ "$(mode_of demo)" != "Default Default" ]; then
  echo "FAIL: the client-side helm upgrade removed the list entries' mode; the premise of this test is wrong"
  FAIL=1
fi

###############################################################################
# Variant E: a server-side release, whose upgrade does replace the list
###############################################################################
if [ "$HELM4" = true ]; then
  expect_exit "E three-way server-side" 2 demo-ssa "$WORK/chart" -n "$NS" --three-way-merge
  helm upgrade demo-ssa "$WORK/chart" -n "$NS" >/dev/null
  if [ -n "$(mode_of demo-ssa)" ]; then
    echo "FAIL: the server-side helm upgrade kept the list entries' mode; the premise of this test is wrong"
    FAIL=1
  fi
  expect_exit "E three-way server-side after upgrade" 0 demo-ssa "$WORK/chart" -n "$NS" --three-way-merge
fi

###############################################################################
finish
