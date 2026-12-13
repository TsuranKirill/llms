#!/usr/bin/env bash
set -eu
cd /workspace/exp
PY=/opt/strata/.venv/bin/python
# Run start.sh and build.sh first. Only one benchmark server may be active.
for phase in english speed full; do "$PY" measure4.py fork "$phase"; done
for phase in english speed full near paired; do "$PY" measure4.py fork-vector "$phase"; done
for depth in 4 5 6; do "$PY" measure4.py "fork-vector-k$depth" module; done
for phase in full speed; do "$PY" measure4.py fork-vector-k5 "$phase"; done
python3 -I -S check_modules.py > module-checks.jsonl
# Optional release-engine comparison on the same weights.
"$PY" measure4.py release english
