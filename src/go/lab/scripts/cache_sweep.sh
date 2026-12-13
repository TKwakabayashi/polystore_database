#!/usr/bin/env bash
# Runs a lab spec once per Neo4j page cache size: recreates the neo4j container with NEO4J_PAGECACHE, waits until
# it has started, runs `lab run` into results/<date>_<name>/pc_<size>/, and summarizes the sizes with
# analysis/sweep.py (the curve of time and page faults against the page cache).
#
#   src/go/lab/scripts/cache_sweep.sh -e datastore/datasets/ldbc_snb_sf1/dataset.env -s SPEC -n NAME 512m 1g 2g
#
# Paths are relative to the repository root. Other compose variables (NEO4J_HEAP_MAX, *_MEM_LIMIT,
# MYSQL_BUFFER_POOL, ...) pass through from the environment. RocksDB placements need GO_TAGS=rocksdb and the cgo
# variables in src/go/stores/conn/rocksdb.go. Neo4j refuses to start when heap + page cache exceed the docker VM.
set -euo pipefail
root=$(cd "$(dirname "$0")/../../../.." && pwd)
usage() { echo "usage: $0 -e ENV_FILE -s SPEC -n NAME SIZE..." >&2; exit 2; }
env_file="" spec="" name=""
while getopts "e:s:n:" o; do
  case $o in
    e) env_file=$OPTARG ;;
    s) spec=$OPTARG ;;
    n) name=$OPTARG ;;
    *) usage ;;
  esac
done
shift $((OPTIND - 1))
[ -n "$env_file" ] && [ -n "$spec" ] && [ -n "$name" ] && [ $# -gt 0 ] || usage
abs() { (cd "$root" && cd "$(dirname "$1")" && echo "$(pwd)/$(basename "$1")"); }
env_file=$(abs "$env_file")
spec=$(abs "$spec")
out="$root/results/$(date +%Y%m%d-%H%M%S)_$name"
mkdir -p "$out"

compose() { (cd "$root/datastore/docker" && docker compose --env-file "$env_file" "$@"); }

for size in "$@"; do
  echo "== page cache $size"
  since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  NEO4J_PAGECACHE=$size compose up -d --force-recreate neo4j
  c=$(compose ps -q neo4j)
  for i in $(seq 1 180); do
    if docker logs --since "$since" "$c" 2>&1 | grep -q "Started\."; then break; fi
    if [ "$(docker inspect -f '{{.State.Running}}' "$c")" != "true" ]; then
      echo "neo4j stopped (heap + page cache larger than the docker VM?)" >&2
      docker logs --tail 20 "$c" >&2
      exit 1
    fi
    [ "$i" -lt 180 ] || { echo "neo4j did not start" >&2; exit 1; }
    sleep 2
  done
  (cd "$root/src/go" && go run ${GO_TAGS:+-tags "$GO_TAGS"} ./cmd/lab run -spec "$spec" -out "$out/pc_$size")
done
python3 "$root/analysis/sweep.py" "$out"
