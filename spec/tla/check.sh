#!/bin/sh
set -eu
cd "$(dirname "$0")"

JAR="${TLA_JAR:-.cache/tla2tools.jar}"
URL="${TLA_JAR_URL:-https://github.com/tlaplus/tlaplus/releases/download/v1.8.0/tla2tools.jar}"
if [ ! -f "$JAR" ]; then
  mkdir -p "$(dirname "$JAR")"
  echo "downloading $URL"
  curl -fsSL -o "$JAR.tmp" "$URL"
  mv "$JAR.tmp" "$JAR"
fi

tlc() {
  java -XX:+UseParallelGC -cp "$JAR" tlc2.TLC -deadlock -workers auto -metadir .cache/states -config "$1" "$2"
}

pass() {
  echo "== $1 (must pass) =="
  out="$(tlc "$1" "$2" 2>&1)" || { echo "$out"; echo "FAIL: TLC reported an error for $1"; exit 1; }
  echo "$out" | grep -E "states generated|distinct states found|No error has been found|depth of the complete" || true
  echo "$out" | grep -q "Model checking completed. No error has been found." || { echo "$out"; echo "FAIL: $1"; exit 1; }
}

pass MCDelivery.cfg MCDelivery.tla
pass MCRetention.cfg MCRetention.tla
pass MCConcurrency.cfg MCConcurrency.tla
pass MCDestinationSlots.cfg DestinationSlots.tla
pass MCCircuitGate.cfg CircuitGate.tla
pass MCNamedTunnel.cfg NamedTunnel.tla
pass MCMockScenario.cfg MockScenario.tla
pass MCGateway.cfg Gateway.tla
pass MCWorkflowJoin.cfg WorkflowJoin.tla

echo "== MCMockScenarioMutation.cfg (must be violated) =="
out="$(tlc MCMockScenarioMutation.cfg MockScenario.tla 2>&1)" && { echo "$out"; echo "FAIL: expected an illegal scenario reply"; exit 1; }
echo "$out" | grep -q "Invariant LegalReplies is violated" || { echo "$out"; echo "FAIL: unexpected TLC error"; exit 1; }
echo "$out" | grep -E "Invariant LegalReplies is violated|^State [0-9]+: " | head -12

echo "== MCWorkflowJoinMutation.cfg (must be violated) =="
out="$(tlc MCWorkflowJoinMutation.cfg WorkflowJoin.tla 2>&1)" && { echo "$out"; echo "FAIL: expected a second join progression"; exit 1; }
echo "$out" | grep -q "Invariant JoinOnce is violated" || { echo "$out"; echo "FAIL: unexpected TLC error"; exit 1; }
echo "$out" | grep -E "Invariant JoinOnce is violated|^State [0-9]+: " | head -12

echo "== MCNamedTunnelMutation.cfg (must be violated) =="
out="$(tlc MCNamedTunnelMutation.cfg NamedTunnel.tla 2>&1)" && { echo "$out"; echo "FAIL: expected a stale tunnel transmission"; exit 1; }
echo "$out" | grep -q "Invariant FencedTransmission is violated" || { echo "$out"; echo "FAIL: unexpected TLC error"; exit 1; }
echo "$out" | grep -E "Invariant FencedTransmission is violated|^State [0-9]+: " | head -12

echo "== MCDuplicates.cfg (must be violated) =="
out="$(tlc MCDuplicates.cfg MCDelivery.tla 2>&1)" && { echo "$out"; echo "FAIL: expected a counterexample, TLC found none"; exit 1; }
echo "$out" | grep -q "Invariant AtMostOnce is violated" || { echo "$out"; echo "FAIL: unexpected TLC error"; exit 1; }
echo "$out" | grep -E "Invariant AtMostOnce is violated|^State [0-9]+: " | head -12
echo "OK: every configuration holds, and duplicates are possible as documented."
rm -rf .cache/states
rm -f ./*_TTrace_*
