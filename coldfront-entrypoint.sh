#!/usr/bin/env bash
#
# ColdFront wrapper around pgEdge's docker-entrypoint.sh. It appends ColdFront's
# settings as -c arguments and execs that entrypoint, so POSTGRES_* variables,
# _FILE secrets and /docker-entrypoint-initdb.d/ keep working. -c rather than
# writing postgresql.conf: appending on every start would grow the file, and
# args apply to an already-initialised PGDATA. Postgres under CloudNativePG
# never reaches here -- CNPG runs its own instance manager and configures from
# the Cluster spec -- but a Kubernetes Job running one of the tools does.

set -o errexit
set -o nounset

# pg_duckdb refuses a non-UTF8 database and pgEdge's initdb defaults to
# SQL_ASCII. Prepended, so an operator's own value still wins.
export POSTGRES_INITDB_ARGS="--encoding=UTF8 --locale=C ${POSTGRES_INITDB_ARGS:-}"

# --- the Go tools ---------------------------------------------------------
# Since ColdFront 1.0.0-beta3 the archiver, partitioner and compactor read
# their configuration from the server (coldfront.partition_config,
# coldfront.storage_secret, and the coldfront.warehouse and
# coldfront.lakekeeper_endpoint settings) and connect from --dsn or the libpq
# environment (PGHOST, PGUSER, PGSSLCERT, ...), as psql does. A deployment
# YAML is only for a one-time "import --config", which the caller passes
# itself. So the tools run unchanged: injecting -config would put it ahead of
# a subcommand, which then never runs, and the compactor has no such flag.
case ${1:-} in
archiver | partitioner | compactor)
    _cf_tool=$1
    shift
    exec "/usr/bin/${_cf_tool}" "$@"
    ;;
esac

# libpq keyword/value quoting for the loopback DSN: single-quote the value and
# backslash-escape backslashes and quotes, so a space or quote in a role or
# database name cannot split the DSN or end a value early.
_cf_dsn_quote() {
    printf "'%s'" "$(printf '%s' "$1" | sed "s/[\\\\']/\\\\&/g")"
}

# docker-entrypoint.sh turns a leading option into "postgres $@", but only after
# this wrapper has run. Normalising first keeps `run <image> -c work_mem=...` on
# the branch below instead of silently starting without the preloads.
case ${1:-} in
-*) set -- postgres "$@" ;;
esac

if [ "${1:-}" = "postgres" ]; then
    shift

    # coldfront.so installs DML-routing hooks and an XactCallback, pg_duckdb
    # installs planner and executor hooks, so both need preloading. autoinstall
    # is off because the RPM ships all four loadable extensions and httpfs is
    # compiled into libduckdb -- with allow_unsigned also on, leaving it enabled
    # would mean fetching unsigned code at runtime.
    args=(
        -c shared_preload_libraries="${COLDFRONT_PRELOAD}"
        -c duckdb.extension_directory="${COLDFRONT_EXTENSION_DIR}"
        -c duckdb.autoinstall_known_extensions=false
        -c duckdb.autoload_known_extensions=true
        -c duckdb.allow_unsigned_extensions=true
    )

    # Unset rather than defaulted when absent: coldfront reads these with
    # current_setting(..., true), so the image still starts as a plain node with
    # the extension present but idle.
    if [ -n "${COLDFRONT_WAREHOUSE:-}" ]; then
        args+=(-c coldfront.warehouse="${COLDFRONT_WAREHOUSE}")
    fi
    if [ -n "${COLDFRONT_LAKEKEEPER:-}" ]; then
        args+=(-c coldfront.lakekeeper_endpoint="${COLDFRONT_LAKEKEEPER}")
    fi

    # Loopback DSN for coldfront.ensure_pg_attached(). Derived from the same
    # variables pgEdge's entrypoint uses for the role and database, following
    # its defaulting (POSTGRES_DB falls back to POSTGRES_USER). Override where
    # the socket lives elsewhere -- CNPG forces /controller/run.
    if [ -z "${COLDFRONT_LOCAL_PG_DSN:-}" ]; then
        _cf_user="${POSTGRES_USER:-postgres}"
        COLDFRONT_LOCAL_PG_DSN="host=$(_cf_dsn_quote "${COLDFRONT_SOCKET_DIR:-/var/run/postgresql}")"
        COLDFRONT_LOCAL_PG_DSN+=" dbname=$(_cf_dsn_quote "${POSTGRES_DB:-${_cf_user}}")"
        COLDFRONT_LOCAL_PG_DSN+=" user=$(_cf_dsn_quote "${_cf_user}")"
        COLDFRONT_LOCAL_PG_DSN+=" application_name=coldfront_pglocal"
    fi
    args+=(-c coldfront.local_pg_dsn="${COLDFRONT_LOCAL_PG_DSN}")

    # pg_duckdb gates DuckDB on membership of this role; unset keeps its stock
    # superuser-only default.
    if [ -n "${COLDFRONT_DUCKDB_ROLE:-}" ]; then
        args+=(-c duckdb.postgres_role="${COLDFRONT_DUCKDB_ROLE}")
    fi

    # Operator arguments last, so an explicit -c wins.
    set -- postgres "${args[@]}" "$@"
fi

exec /usr/local/bin/docker-entrypoint.sh "$@"
