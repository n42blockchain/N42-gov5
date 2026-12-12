# Linux fleet environment for this box. Source before any qs script.
source /data/blockchain/faucet.env
export QS_ROOT=/data/blockchain
export QS_SEED=/data/blockchain/qs-era-linux
export QS_BASE=/data/blockchain/qs-replay-linux
export QS_UDP_BASE=31000
export QS_VALIDATORS=$HOME/qs-validators.md
ulimit -n 65536
