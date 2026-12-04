#!/bin/sh
# Model-checks the delivery state machine with TLC.
#
#   1. MCDelivery.cfg must pass: all safety and liveness properties hold.
#   2. MCDuplicates.cfg must fail: TLC must find a trace in which the destination
#      accepts one delivery twice. Delivery is at-least-once, not exactly-once.
#
# Needs Java 11 or later. Downloads tla2tools.jar (about 4 MB) on the first run.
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
  java -XX:+UseParallelGC -cp "$JAR" tlc2.TLC -deadlock -workers auto -metadir .cache/states -config "$1" MCDelivery.tla
}

echo "== 1/2 safety and liveness (must pass) =="
out="$(tlc MCDelivery.cfg 2>&1)" || { echo "$out"; echo "FAIL: TLC reported an error"; exit 1; }
echo "$out" | grep -E "states generated|distinct states found|No error has been found|depth of the complete" || true
echo "$out" | grep -q "Model checking completed. No error has been found." || { echo "$out"; echo "FAIL"; exit 1; }

echo "== 2/2 at-most-once (must be violated) =="
out="$(tlc MCDuplicates.cfg 2>&1)" && { echo "$out"; echo "FAIL: expected a counterexample, TLC found none"; exit 1; }
echo "$out" | grep -q "Invariant AtMostOnce is violated" || { echo "$out"; echo "FAIL: unexpected TLC error"; exit 1; }
echo "$out" | grep -E "Invariant AtMostOnce is violated|^State [0-9]+: " | head -12
echo "OK: the model holds, and duplicates are possible as documented."
rm -rf .cache/states
rm -f ./*_TTrace_*
