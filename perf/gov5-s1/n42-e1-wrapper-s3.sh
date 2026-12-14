#!/bin/bash
# E=1 fleet launcher (n42-26 session, branch n26/gov5-e1, docs/GOV5_5M_GAP_20261026.md).
# Point QS_BIN / N42_BIN at this file. It execs the real binary with the
# same arguments, so the pid and the bench-run.sh cmdline check are unchanged.
#   node0       : executor, N42_E1_SERVE, N42_PARALLEL_WORKERS=$E1_EXEC_WORKERS (32),
#                 --pprof.maxcpu $E1_EXEC_MAXCPU
#   node1..6    : light,    N42_E1_SOURCE, --pprof.maxcpu $E1_LIGHT_MAXCPU
# E1_OFF=1 runs the real binary unchanged (control leg with the same build).
set -u
REAL=${E1_REAL_BIN:-/data/blockchain/gov5-work/n42-e1s}
ADDR=${E1_ADDR:-127.0.0.1:29790}
[[ ${E1_OFF:-0} == 1 ]] && exec "$REAL" "$@"
args=("$@")
dir=""
for ((k = 0; k < ${#args[@]}; k++)); do
  [[ ${args[k]} == --data.dir ]] && dir=${args[k + 1]}
done
pin=()
case $dir in
  *qs-node0) [[ ${S2_TRUST:-0} == 1 ]] && export N42_PERF_S2_TRUST_SENDERS=1 N42_PERF_S2_AUDIT=${S2_AUDIT:-64}; [[ -n ${E1_EXEC_RECOVW:-} ]] && export N42_FRAME_RECOVER_WORKERS=$E1_EXEC_RECOVW; export N42_E1_SERVE=$ADDR N42_PARALLEL_WORKERS=${E1_EXEC_WORKERS:-32}; cpu=${E1_EXEC_MAXCPU:-128}; [[ -n ${E1_EXEC_GOMEMLIMIT:-} ]] && export GOMEMLIMIT=$E1_EXEC_GOMEMLIMIT; [[ -n ${E1_EXEC_GOGC:-} ]] && export GOGC=$E1_EXEC_GOGC; [[ -n ${E1_EXEC_MDBX_SYNC:-} ]] && export N42_MDBX_SYNC=$E1_EXEC_MDBX_SYNC; [[ -n ${E1_EXEC_MDBXSYNC2:-} ]] && export N42_MDBX_SYNC=$E1_EXEC_MDBXSYNC2; [[ -n ${E1_EXEC_FRAMELOG_SYNC:-} ]] && export N42_FRAME_LOG_SYNC=$E1_EXEC_FRAMELOG_SYNC; [[ -n ${E1_EXEC_QMDB_TWIGSET:-} ]] && export N42_QMDB_FLUSH_TWIG_SET=$E1_EXEC_QMDB_TWIGSET; [[ -n ${E1_EXEC_CPUS:-} ]] && pin=(taskset -c "$E1_EXEC_CPUS") ;;
  *qs-node6) [[ ${S1_LIGHT:-0} == 1 ]] && export N42_PERF_S1_NOFRAMES=1; [[ -n ${E1_NODE6_ENV:-} ]] && export ${E1_NODE6_ENV}; export N42_E1_SOURCE=http://$ADDR; cpu=${E1_LIGHT_MAXCPU:-12}; [[ -n ${E1_LIGHT_GODEBUG:-} ]] && export GODEBUG=${GODEBUG:+$GODEBUG,}$E1_LIGHT_GODEBUG; [[ -n ${E1_REST_CPUS:-} ]] && pin=(taskset -c "$E1_REST_CPUS") ;;
  *qs-node[1-6]) [[ ${S1_LIGHT:-0} == 1 ]] && export N42_PERF_S1_NOFRAMES=1; export N42_E1_SOURCE=http://$ADDR; cpu=${E1_LIGHT_MAXCPU:-12}; [[ -n ${E1_LIGHT_GODEBUG:-} ]] && export GODEBUG=${GODEBUG:+$GODEBUG,}$E1_LIGHT_GODEBUG; [[ -n ${E1_REST_CPUS:-} ]] && pin=(taskset -c "$E1_REST_CPUS") ;;
  *) exec "$REAL" "$@" ;;
esac
for ((k = 0; k < ${#args[@]}; k++)); do
  [[ ${args[k]} == --pprof.maxcpu ]] && args[k + 1]=$cpu
done
exec "${pin[@]}" "$REAL" "${args[@]}"
