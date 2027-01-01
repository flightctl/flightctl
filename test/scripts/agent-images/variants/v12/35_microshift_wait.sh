#!/usr/bin/bash
# The MicroShift checks that run after this one only look every 20 seconds. Wait here
# until they will succeed the first time they look. This never fails: whether
# MicroShift is healthy is up to them.
#
# MicroShift also wants its router to be ready for 30 seconds, and its DNS for 9,
# before they count as available. The tests do not need that, so drop it.
export KUBECONFIG=/var/lib/microshift/resources/kubeadmin/kubeconfig

kube() { oc --request-timeout=5s "$@" 2>/dev/null; }

no_min_ready() { kube patch "$1" -n "$2" --type=merge -p '{"spec":{"minReadySeconds":0}}' > /dev/null; }

available() {
    # One line per workload: <namespace>/<name> <wanted pods> <available pods>
    local workloads name
    workloads="$(
        kube get deployments -A -o go-template='{{range .items}}{{.metadata.namespace}}/{{.metadata.name}} {{.spec.replicas}} {{or .status.availableReplicas 0}}{{"\n"}}{{end}}' &&
        kube get daemonsets -A -o go-template='{{range .items}}{{.metadata.namespace}}/{{.metadata.name}} {{or .status.desiredNumberScheduled 1}} {{or .status.numberAvailable 0}}{{"\n"}}{{end}}'
    )" || return 1
    for name in openshift-dns/dns-default openshift-dns/node-resolver openshift-ingress/router-default \
        openshift-service-ca/service-ca kube-system/csi-snapshot-controller \
        topolvm-system/topolvm-controller topolvm-system/topolvm-node; do
        grep -q "^${name} " <<< "${workloads}" || return 1
    done
    awk '$2 != $3 { exit 1 }' <<< "${workloads}"
}

deadline=$((SECONDS + 300))
until { no_min_ready deployment/router-default openshift-ingress &&
    no_min_ready daemonset/dns-default openshift-dns; } || (( SECONDS > deadline )); do
    sleep 1
done
until available || (( SECONDS > deadline )); do
    sleep 1
done
echo "Waited ${SECONDS}s for MicroShift"
