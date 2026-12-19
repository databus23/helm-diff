#!/usr/bin/env bash
# Reproduction test for https://github.com/databus23/helm-diff/issues/730
#
# Feature: "Detect immutable field changes".
#
# Kubernetes does not allow some fields of an existing object to change, so an
# upgrade that changes one fails ("field is immutable", or "Forbidden" for a
# StatefulSet). helm diff showed such a change like any other; it now prints a
# warning on stderr for each affected resource. Each scenario also runs the
# upgrade, so a field that Kubernetes starts to accept shows up here.
#
# Scenarios (each prints its full diff output to the CI log):
#   A. a Deployment selector change is warned about, the exit code stays 2 and
#      the upgrade fails
#   B. volumeClaimTemplates added to a StatefulSet are warned about, and the
#      upgrade fails
#   C. a replicas change is not warned about, and the upgrade succeeds
#   D. a Job hook whose template changes is not warned about (every upgrade
#      recreates hooks), and the upgrade succeeds

set -euo pipefail

ISSUE=730
# shellcheck source=lib.sh
source "$(dirname "$0")/lib.sh"

# check_warning <scenario> <warned|not-warned> <field>
check_warning() {
  local scenario="$1" want="$2" field="$3" got=not-warned
  if strip_ansi < "$WORK/${scenario// /_}.out" | grep -q "^Warning: .* changes immutable field(s) .*${field}"; then
    got=warned
  fi
  if [ "$got" = "$want" ]; then
    echo "OK: scenario [$scenario] ${field} is ${want}"
  else
    echo "FAIL: scenario [$scenario] ${field} is ${got}, want ${want} (#${ISSUE})"
    FAIL=1
  fi
}

# check_upgrade <scenario> <fails|succeeds> <helm upgrade args...>
check_upgrade() {
  local scenario="$1" want="$2" got=succeeds; shift 2
  echo ""
  echo "===== helm upgrade $* [$scenario] ====="
  if ! helm upgrade "$@" 2>&1; then
    got=fails
  fi
  if [ "$got" = "$want" ]; then
    echo "OK: scenario [$scenario] upgrade ${want}"
  else
    echo "FAIL: scenario [$scenario] upgrade ${got}, want ${want} (#${ISSUE})"
    FAIL=1
  fi
}

# deployment <name> <app label> <replicas>
deployment() {
  cat <<YAML
apiVersion: apps/v1
kind: Deployment
metadata:
  name: $1
spec:
  replicas: $3
  selector:
    matchLabels:
      app: $2
  template:
    metadata:
      labels:
        app: $2
    spec:
      containers:
      - name: app
        image: registry.k8s.io/pause:3.10
YAML
}

# statefulset <extra spec lines>
statefulset() {
  cat <<YAML
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: db
spec:
  serviceName: db
  selector:
    matchLabels:
      app: db
  template:
    metadata:
      labels:
        app: db
    spec:
      containers:
      - name: db
        image: registry.k8s.io/pause:3.10
$1
YAML
}

# jobhook <container command...>: the arguments become the quoted entries of
# the container command, so that a bare true or v2 stays a string
jobhook() {
  local entries
  printf -v entries '"%s", ' "$@"
  cat <<YAML
apiVersion: batch/v1
kind: Job
metadata:
  name: migrate
  annotations:
    "helm.sh/hook": pre-install,pre-upgrade
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: migrate
        image: busybox:1.36
        command: [${entries%, }]
YAML
}

kubectl create namespace "$NS" 2>/dev/null || true

###############################################################################
# Scenario A: Deployment selector change
###############################################################################
chart "$WORK/a1" "$(deployment web-a web 1)"
chart "$WORK/a2" "$(deployment web-a web-v2 1)"
helm upgrade -i rel-a "$WORK/a1" -n "$NS" >/dev/null
run_diff "A selector" noassert rel-a "$WORK/a2" -n "$NS"
check_warning "A selector" warned spec.selector
expect_exit "A exit code" 2 rel-a "$WORK/a2" -n "$NS"
check_upgrade "A selector" fails rel-a "$WORK/a2" -n "$NS"

###############################################################################
# Scenario B: volumeClaimTemplates added to a StatefulSet
###############################################################################
chart "$WORK/b1" "$(statefulset '')"
chart "$WORK/b2" "$(statefulset '  volumeClaimTemplates:
  - metadata:
      name: data
    spec:
      accessModes: ["ReadWriteOnce"]
      resources:
        requests:
          storage: 1Mi')"
helm upgrade -i rel-b "$WORK/b1" -n "$NS" >/dev/null
run_diff "B volumeClaimTemplates" noassert rel-b "$WORK/b2" -n "$NS"
check_warning "B volumeClaimTemplates" warned spec.volumeClaimTemplates
check_upgrade "B volumeClaimTemplates" fails rel-b "$WORK/b2" -n "$NS"

###############################################################################
# Scenario C: a replicas change is not an immutable change
###############################################################################
chart "$WORK/c1" "$(deployment web-c web 1)"
chart "$WORK/c2" "$(deployment web-c web 2)"
helm upgrade -i rel-c "$WORK/c1" -n "$NS" >/dev/null
run_diff "C replicas" noassert rel-c "$WORK/c2" -n "$NS"
check_warning "C replicas" not-warned "spec"
check_upgrade "C replicas" succeeds rel-c "$WORK/c2" -n "$NS"

###############################################################################
# Scenario D: a hook is recreated by every upgrade, so its template may change
###############################################################################
chart "$WORK/d1" "$(jobhook true)"
chart "$WORK/d2" "$(jobhook true v2)"
helm upgrade -i rel-d "$WORK/d1" -n "$NS" >/dev/null
run_diff "D job hook" noassert rel-d "$WORK/d2" -n "$NS"
check_warning "D job hook" not-warned "spec"
check_upgrade "D job hook" succeeds rel-d "$WORK/d2" -n "$NS"

###############################################################################
finish
