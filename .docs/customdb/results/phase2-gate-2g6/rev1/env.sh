# sourced by the 2g6fix drivers
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g6fix
SRC=/nfs/users/nfs_s/sb10/src/go/github.com/VertebrateResequencing/wr
WD=$SRC/developers/wrdev.sh
unset $(compgen -v | grep '^OS_') 2>/dev/null
export HOME=$W/home GOCACHE=/software/hgi/envs/sb10/go/build_cache GOFLAGS=-p=2 GOPROXY=off GOTELEMETRY=off \
  GOPATH=/software/hgi/envs/sb10/go GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod
export WRDEV_ROOT=$W/root DEV_PORT=53510 DEV_WEB=53511 PROD_PORT=53512 PROD_WEB=53513
