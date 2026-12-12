#!/usr/bin/env bash
# Reproduction test for https://github.com/databus23/helm-diff/issues/1119
#
# Bug: for a release Helm upgrades with server-side apply, --three-way-merge
# previews another request than the upgrade makes. It computes a merge patch
# from the two release manifests and the live object, while the upgrade sends
# the new manifest whole and lets the API server work out the result from who
# owns each field. The two disagree wherever field ownership or the list types
# of a CRD decide the outcome:
#
#   - A field somebody else changed is a conflict. The upgrade fails on it, or
#     overwrites it with --force-conflicts. The diff left such a field out when
#     the chart changed elsewhere in the object, and never said that the
#     upgrade would fail.
#   - A list the CRD keys by a field (x-kubernetes-list-type: map) keeps the
#     fields other managers own inside an entry. The diff reported them as
#     removed, since a merge patch replaces a list whole.
#
# The diff now sends what the upgrade sends, as a dry-run.
#
# Scenarios (each prints its full diff output to the CI log):
#   A. atomic list changed outside the chart, chart changes elsewhere: the
#      diff shows the list being set back and warns that the upgrade would
#      fail, naming the field and its manager
#   B. the same with the chart unchanged
#   C. the same with --force-conflicts: the same diff, and nothing to warn of
#   D. --three-way-merge-mode client cannot know about field ownership and
#      still shows the chart's change only
#   E. keyed list with a field of another manager, chart unchanged: no change
#   F. the same with the chart changing elsewhere: only that change
#   G. first server-side upgrade of a client-side release: Helm takes over its
#      own client-side fields first, so nothing is in conflict
#
# Server-side apply came with Helm 4, so there is nothing to test on Helm 3.

set -euo pipefail

ISSUE=1119
# shellcheck source=lib.sh
source "$(dirname "$0")/lib.sh"

case "$(helm version --template '{{.Version}}')" in
  v4.*) ;;
  *)
    echo "issue #${ISSUE}: Helm 3 has no server-side apply, nothing to test"
    exit 0
    ;;
esac

kubectl create namespace "$NS" 2>/dev/null || true

kubectl apply -f - >/dev/null <<YAML
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: demos.issue${ISSUE}.example.com
spec:
  group: issue${ISSUE}.example.com
  names: {kind: Demo, plural: demos, singular: demo}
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
              files:
                type: array
                items:
                  type: object
                  properties:
                    path: {type: string}
              items:
                type: array
                x-kubernetes-list-type: map
                x-kubernetes-list-map-keys: [name]
                items:
                  type: object
                  required: [name]
                  properties:
                    name: {type: string}
                    mode: {type: string}
YAML
kubectl wait --for condition=established --timeout=60s "crd/demos.issue${ISSUE}.example.com" >/dev/null

# demo <release> <jsonpath> prints a field of the release's Demo.
demo() {
  kubectl get "demos.issue${ISSUE}.example.com" "$1" -n "$NS" -o jsonpath="$2"
}

# expect_output <scenario> <shows|hides> <pattern> fails the test unless the
# output of the scenario, which expect_exit has run, does or does not match.
expect_output() {
  local scenario="$1" want="$2" pattern="$3" found=hides
  strip_ansi < "$WORK/${scenario// /_}.out" > "$WORK/stripped.out"
  if grep -Eq -- "$pattern" "$WORK/stripped.out"; then
    found=shows
  fi
  if [ "$found" != "$want" ]; then
    echo "FAIL: scenario [$scenario] $found '$pattern'"
    FAIL=1
  fi
}

# The chart renders an atomic list, a keyed list and a label that changes with
# --set rev, which is how a scenario changes the object away from both lists.
chart "$WORK/chart" "apiVersion: issue${ISSUE}.example.com/v1
kind: Demo
metadata:
  name: {{ .Release.Name }}
  labels:
    rev: {{ .Values.rev | default 1 | quote }}
spec:
  files:
  - path: /etc/custom.conf
  items:
  - name: a
  - name: b
"

DIFF=(--three-way-merge --three-way-merge-mode server)

###############################################################################
# Variants A-D: an atomic list that was changed outside the chart
###############################################################################
helm upgrade -i drift "$WORK/chart" -n "$NS" --server-side=true >/dev/null
kubectl patch "demos.issue${ISSUE}.example.com" drift -n "$NS" --type=merge \
  -p '{"spec":{"files":[{"path":"/etc/custom.tmp"}]}}' >/dev/null

CONFLICT='\.spec\.files: conflict with "kubectl-patch"'

expect_exit "A conflict" 2 drift "$WORK/chart" -n "$NS" --set rev=2 "${DIFF[@]}"
expect_output "A conflict" shows "$CONFLICT"
expect_output "A conflict" shows '^-.*path: /etc/custom\.tmp'
expect_output "A conflict" shows '^\+.*path: /etc/custom\.conf'
expect_output "A conflict" shows '^\+.*rev: "2"'

expect_exit "B conflict chart unchanged" 2 drift "$WORK/chart" -n "$NS" "${DIFF[@]}"
expect_output "B conflict chart unchanged" shows "$CONFLICT"
expect_output "B conflict chart unchanged" shows '^\+.*path: /etc/custom\.conf'

expect_exit "C force-conflicts" 2 drift "$WORK/chart" -n "$NS" --set rev=2 "${DIFF[@]}" --force-conflicts
expect_output "C force-conflicts" hides "$CONFLICT"
expect_output "C force-conflicts" shows '^\+.*path: /etc/custom\.conf'
expect_output "C force-conflicts" shows '^\+.*rev: "2"'

expect_exit "D client mode" 2 drift "$WORK/chart" -n "$NS" --set rev=2 --three-way-merge --three-way-merge-mode client
expect_output "D client mode" shows '^\+.*rev: "2"'
expect_output "D client mode" hides "$CONFLICT"
expect_output "D client mode" hides '^[-+].*path:'

# The upgrade itself fails on the conflict, and overwrites the list when told
# to; this is the behavior the diffs above must agree with.
if helm upgrade drift "$WORK/chart" -n "$NS" --set rev=2 >/dev/null 2>&1; then
  echo "FAIL: helm upgrade did not fail on the conflict; the premise of this test is wrong"
  FAIL=1
fi
helm upgrade drift "$WORK/chart" -n "$NS" --set rev=2 --force-conflicts >/dev/null
if [ "$(demo drift '{.spec.files[*].path}')" != "/etc/custom.conf" ]; then
  echo "FAIL: helm upgrade --force-conflicts did not set the list back; the premise of this test is wrong"
  FAIL=1
fi
expect_exit "after the forced upgrade" 0 drift "$WORK/chart" -n "$NS" --set rev=2 "${DIFF[@]}"

###############################################################################
# Variants E-F: a keyed list in which another manager owns a field
###############################################################################
helm upgrade -i keyed "$WORK/chart" -n "$NS" --server-side=true >/dev/null
kubectl apply -n "$NS" --server-side --field-manager=other-controller -f - >/dev/null <<YAML
apiVersion: issue${ISSUE}.example.com/v1
kind: Demo
metadata:
  name: keyed
spec:
  items:
  - name: a
    mode: Extra
YAML

expect_exit "E keyed list" 0 keyed "$WORK/chart" -n "$NS" "${DIFF[@]}"

expect_exit "F keyed list chart changed" 2 keyed "$WORK/chart" -n "$NS" --set rev=2 "${DIFF[@]}"
expect_output "F keyed list chart changed" shows '^\+.*rev: "2"'
expect_output "F keyed list chart changed" hides '^[-+].*mode:'

# The upgrade leaves the other manager's field where it is.
helm upgrade keyed "$WORK/chart" -n "$NS" --set rev=2 >/dev/null
if [ "$(demo keyed '{.spec.items[*].mode}')" != "Extra" ]; then
  echo "FAIL: helm upgrade removed the other manager's field; the premise of this test is wrong"
  FAIL=1
fi

###############################################################################
# Variant G: a client-side release on its first server-side upgrade. Its
# fields belong to the manager of Helm's client-side patches until the upgrade
# hands them to the apply manager, so an apply dry-run on its own would take
# every field the chart changes for a conflict. This upgrade is previewed with
# the patch, as before.
###############################################################################
helm upgrade -i moved "$WORK/chart" -n "$NS" --server-side=false >/dev/null

expect_exit "G first server-side upgrade" 2 moved "$WORK/chart" -n "$NS" --set rev=2 --server-side=true "${DIFF[@]}"
expect_output "G first server-side upgrade" shows '^\+.*rev: "2"'
expect_output "G first server-side upgrade" hides 'conflict with'

helm upgrade moved "$WORK/chart" -n "$NS" --set rev=2 --server-side=true >/dev/null
expect_exit "G after the upgrade" 0 moved "$WORK/chart" -n "$NS" --set rev=2 "${DIFF[@]}"

###############################################################################
finish
