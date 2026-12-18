##############################
# base image for all flavors #
##############################

# What each chained stage builds FROM. Declared here because an ARG used in a
# FROM must precede the first FROM. The default names the stage above it, giving
# one build graph; a registry reference instead starts that stage from an
# already-published image, which is what a per-flavor CI wave needs.
ARG POSTGRES_IMAGE=postgres
ARG MINIMAL_IMAGE=minimal
ARG STANDARD_IMAGE=standard

FROM rockylinux/rockylinux:9-ubi AS base

ARG PACKAGE_RELEASE_CHANNEL=""
ARG POSTGRES_USER_ID="26"
COPY docker-entrypoint.sh docker-ensure-initdb.sh /usr/local/bin/

RUN <<EOF
#!/usr/bin/env bash

set -o errexit
set -o pipefail
set -o nounset

useradd -u ${POSTGRES_USER_ID} -m postgres -s /bin/bash

dnf install -y epel-release dnf
dnf config-manager --set-enabled crb
dnf update -y --allowerasing

# Put the hybrid post-quantum groups (X25519MLKEM768 first) at the front of
# every TLS handshake the image makes, PostgreSQL's libpq included, so Spock
# subscriptions and other client connections negotiate hybrid key exchange
# with any server that offers it and fall back to X25519 with one that does
# not. A PostgreSQL 18 or later server offers it only once ssl_groups lists it.
update-crypto-policies --set DEFAULT:PQ

# downloads.pgedge.com, not dnf.pgedge.com: the gated repository cannot serve
# the package that configures access to it.
dnf install -y https://downloads.pgedge.com/reporpm/pgedge-release-latest.noarch.rpm
if [[ -n "${PACKAGE_RELEASE_CHANNEL}" ]]; then
    sed -i "s|release|${PACKAGE_RELEASE_CHANNEL}|g" /etc/yum.repos.d/pgedge.repo
fi

mkdir /docker-entrypoint-initdb.d

EOF

#############################
# PostgreSQL-only base image #
#############################
#
# Spock-independent: built once per major, shared across spock lines.

FROM base AS postgres

ARG POSTGRES_PACKAGE_LIST_FILE
ARG TARGETARCH
ARG POSTGRES_MAJOR_VERSION

COPY packagelists/${TARGETARCH}/${POSTGRES_PACKAGE_LIST_FILE} /usr/share/pgedge/packages.txt

RUN --mount=type=secret,id=repo_client_crt \
    --mount=type=secret,id=repo_client_key \
    <<EOF
#!/usr/bin/env bash

set -o errexit
set -o pipefail
set -o nounset

# The pgEdge repositories authenticate clients with mutual TLS. BuildKit mounts
# the secrets for this RUN alone and never writes them to a layer; the copies
# pgedge-subscription-manager installs are removed, and the repositories
# disabled again, before this layer is committed. So the image carries no
# credentials and no repository it cannot reach.
trap 'rm -f /etc/pki/pgedge/client.crt /etc/pki/pgedge/client.key; dnf config-manager --set-disabled "pgedge*" >/dev/null 2>&1 || true' EXIT

# A chained stage starts FROM a published parent built before the repositories
# were gated: its pgedge-release predates pgedge-subscription-manager and its
# repository definition is enabled, pointing at a host it can no longer reach.
# Disable those definitions and replace the package first, so neither this
# install nor the channel rewrite below depends on when the parent was built.
dnf config-manager --set-disabled "pgedge*" >/dev/null 2>&1 || true
command -v pgedge-subscription-manager >/dev/null 2>&1 \
    || dnf install -y --disablerepo="pgedge*" \
       https://downloads.pgedge.com/reporpm/pgedge-release-latest.noarch.rpm


pgedge-subscription-manager install /run/secrets/repo_client_crt /run/secrets/repo_client_key --force

xargs dnf install -y < /usr/share/pgedge/packages.txt
# Update eligible packages (including transitive dependencies pulled in
# above) so the image ships with security fixes, without upgrading pgedge-*
# packages: the packagelist pins them, and the tag names those versions, so a
# newer build in the channel must not replace them.
dnf update -y --exclude='pgedge-*'
dnf clean all

# A PostgreSQL 18 or later server picks its key-exchange groups from
# ssl_groups, not from the crypto policy, and the built-in default
# ('X25519:prime256v1') has no post-quantum group. Set it in the sample that
# initdb copies into every new data directory, the hybrid group first and the
# classical groups as fallback, so a server with ssl on negotiates
# X25519MLKEM768 with a client that offers it and X25519 or P-256 with one that
# does not. An existing data directory keeps its own postgresql.conf.
if (( POSTGRES_MAJOR_VERSION >= 18 )); then
    sample="/usr/pgsql-${POSTGRES_MAJOR_VERSION}/share/postgresql.conf.sample"
    sed -i "s|^#ssl_groups = .*|ssl_groups = 'X25519MLKEM768:X25519:prime256v1'|" "${sample}"
    grep -q "^ssl_groups = 'X25519MLKEM768:X25519:prime256v1'$" "${sample}"
fi

EOF

ENV PGDATA=/var/lib/pgsql/${POSTGRES_MAJOR_VERSION}/data
RUN install --verbose --directory --owner postgres --group postgres --mode 1777 "$PGDATA"

USER postgres

ENV PG_MAJOR=${POSTGRES_MAJOR_VERSION}
ENV PATH=$PATH:/usr/pgsql-${POSTGRES_MAJOR_VERSION}/bin

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]

# We set the default STOPSIGNAL to SIGINT, which corresponds to what PostgreSQL
# calls "Fast Shutdown mode" wherein new connections are disallowed and any
# in-progress transactions are aborted, allowing PostgreSQL to stop cleanly and
# flush tables to disk.
#
# See https://www.postgresql.org/docs/current/server-shutdown.html for more details
# about available PostgreSQL server shutdown signals.
#
# See also https://www.postgresql.org/docs/current/server-start.html for further
# justification of this as the default value, namely that the example (and
# shipped) systemd service files use the "Fast Shutdown mode" for service
# termination.
#
STOPSIGNAL SIGINT
#
# An additional setting that is recommended for all users regardless of this
# value is the runtime "--stop-timeout" (or your orchestrator/runtime's
# equivalent) for controlling how long to wait between sending the defined
# STOPSIGNAL and sending SIGKILL.
#
# The default in most runtimes (such as Docker) is 10 seconds, and the
# documentation at https://www.postgresql.org/docs/current/server-start.html notes
# that even 90 seconds may not be long enough in many instances.

EXPOSE 5432
CMD ["postgres"]

###########################
# minimal-flavored image  #
###########################

FROM ${POSTGRES_IMAGE} AS minimal

ARG PACKAGE_LIST_FILE
ARG TARGETARCH
ARG POSTGRES_MAJOR_VERSION
ARG PACKAGE_RELEASE_CHANNEL=""

# The inherited stage ends as USER postgres.
USER root

COPY packagelists/${TARGETARCH}/${PACKAGE_LIST_FILE} /usr/share/pgedge/packages.txt

RUN --mount=type=secret,id=repo_client_crt \
    --mount=type=secret,id=repo_client_key \
    <<EOF
#!/usr/bin/env bash

set -o errexit
set -o pipefail
set -o nounset

# The pgEdge repositories authenticate clients with mutual TLS. BuildKit mounts
# the secrets for this RUN alone and never writes them to a layer; the copies
# pgedge-subscription-manager installs are removed, and the repositories
# disabled again, before this layer is committed. So the image carries no
# credentials and no repository it cannot reach.
trap 'rm -f /etc/pki/pgedge/client.crt /etc/pki/pgedge/client.key; dnf config-manager --set-disabled "pgedge*" >/dev/null 2>&1 || true' EXIT

# A chained stage starts FROM a published parent built before the repositories
# were gated: its pgedge-release predates pgedge-subscription-manager and its
# repository definition is enabled, pointing at a host it can no longer reach.
# Disable those definitions and replace the package first, so neither this
# install nor the channel rewrite below depends on when the parent was built.
dnf config-manager --set-disabled "pgedge*" >/dev/null 2>&1 || true
command -v pgedge-subscription-manager >/dev/null 2>&1 \
    || dnf install -y --disablerepo="pgedge*" \
       https://downloads.pgedge.com/reporpm/pgedge-release-latest.noarch.rpm


# The repo config is inherited from the parent image, which may have been built
# from a different channel, so re-point it here rather than relying on the base
# stage. Idempotent: once rewritten there is no "release" left to match.
if [[ -n "${PACKAGE_RELEASE_CHANNEL}" ]]; then
    sed -i "s|release|${PACKAGE_RELEASE_CHANNEL}|g" /etc/yum.repos.d/pgedge.repo
fi

# A delta: the list only adds packages on top of the parent's. It is not
# meant to re-pin a parent package; an older exact version here would make
# dnf downgrade it.
pgedge-subscription-manager install /run/secrets/repo_client_crt /run/secrets/repo_client_key --force

xargs dnf install -y < /usr/share/pgedge/packages.txt
# Update eligible packages without upgrading pgedge-* packages; see the
# postgres stage for why they are excluded.
dnf update -y --exclude='pgedge-*'
dnf clean all

EOF

USER postgres

###########################
# standard-flavored image #
###########################

# Chained rather than a second FROM base: that is what makes the inherited
# layers byte-identical to minimal's -- as parallel stages they shared 1 of 6.
FROM ${MINIMAL_IMAGE} AS standard

ARG STANDARD_PACKAGE_LIST_FILE
ARG TARGETARCH
ARG POSTGRES_MAJOR_VERSION
ARG PACKAGE_RELEASE_CHANNEL=""

# The inherited stage ends as USER postgres.
USER root

COPY packagelists/${TARGETARCH}/${STANDARD_PACKAGE_LIST_FILE} /usr/share/pgedge/packages.txt

RUN --mount=type=secret,id=repo_client_crt \
    --mount=type=secret,id=repo_client_key \
    <<EOF
#!/usr/bin/env bash

set -o errexit
set -o pipefail
set -o nounset

# The pgEdge repositories authenticate clients with mutual TLS. BuildKit mounts
# the secrets for this RUN alone and never writes them to a layer; the copies
# pgedge-subscription-manager installs are removed, and the repositories
# disabled again, before this layer is committed. So the image carries no
# credentials and no repository it cannot reach.
trap 'rm -f /etc/pki/pgedge/client.crt /etc/pki/pgedge/client.key; dnf config-manager --set-disabled "pgedge*" >/dev/null 2>&1 || true' EXIT

# A chained stage starts FROM a published parent built before the repositories
# were gated: its pgedge-release predates pgedge-subscription-manager and its
# repository definition is enabled, pointing at a host it can no longer reach.
# Disable those definitions and replace the package first, so neither this
# install nor the channel rewrite below depends on when the parent was built.
dnf config-manager --set-disabled "pgedge*" >/dev/null 2>&1 || true
command -v pgedge-subscription-manager >/dev/null 2>&1 \
    || dnf install -y --disablerepo="pgedge*" \
       https://downloads.pgedge.com/reporpm/pgedge-release-latest.noarch.rpm


# The repo config is inherited from the parent image, which may have been built
# from a different channel, so re-point it here rather than relying on the base
# stage. Idempotent: once rewritten there is no "release" left to match.
if [[ -n "${PACKAGE_RELEASE_CHANNEL}" ]]; then
    sed -i "s|release|${PACKAGE_RELEASE_CHANNEL}|g" /etc/yum.repos.d/pgedge.repo
fi

# A delta: the list only adds packages on top of the parent's. It is not
# meant to re-pin a parent package; an older exact version here would make
# dnf downgrade it.
pgedge-subscription-manager install /run/secrets/repo_client_crt /run/secrets/repo_client_key --force

xargs dnf install -y < /usr/share/pgedge/packages.txt
# Update eligible packages (including transitive dependencies pulled in
# above) so the image ships with security fixes, without upgrading pgedge-*
# packages: the packagelist pins them, and the tag names those versions, so a
# newer build in the channel must not replace them.
dnf update -y --exclude='pgedge-*'
# Patroni's HTTP client dependencies only ship security fixes for Python >= 3.10
# (urllib3 >= 2.7.0, requests >= 2.33.0), while the system python3 is 3.9. Install
# patroni under python3.12 so it can pull the patched urllib3/requests, resolving
# CVE-2026-44431 and CVE-2026-44432 (urllib3) and CVE-2026-25645 (requests). The
# floors are pinned explicitly (patroni does not constrain them) so the build
# fails loudly if a fixed version is ever unavailable. The psycopg3 extra bundles
# libpq, so patroni no longer relies on the Python 3.9-only system psycopg2.
dnf install -y python3.12 python3.12-pip
python3.12 -m pip install 'patroni[etcd,jsonlogger,psycopg3]==4.1.3' 'urllib3>=2.7.0' 'requests>=2.33.0'
dnf remove -y python3.12-pip
dnf clean all

EOF

ENV PGDATA=/var/lib/pgsql/${POSTGRES_MAJOR_VERSION}/data
RUN install --verbose --directory --owner postgres --group postgres --mode 1777 "$PGDATA"

# supautils.extension_custom_scripts_path scripts. Baked into the image
# rather than a runtime mount: supautils reads these from a plain
# filesystem path with no other configuration hook available. See
# extension-custom-scripts/README.md for the convention new scripts
# follow.
#
# This only places the scripts at a well-known path; it does not load
# supautils or point supautils.extension_custom_scripts_path at this
# directory. Neither is set anywhere in this image, deliberately, the
# same as every other supautils.* setting here: shared_preload_libraries
# is empty by default, so a deployment that wants any of this configures
# it itself in its own postgresql.conf or equivalent.
COPY --chown=postgres:postgres extension-custom-scripts /etc/pgedge/extension-custom-scripts

USER postgres

ENV PG_MAJOR=${POSTGRES_MAJOR_VERSION}
ENV PATH=$PATH:/usr/pgsql-${POSTGRES_MAJOR_VERSION}/bin

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]

# We set the default STOPSIGNAL to SIGINT, which corresponds to what PostgreSQL
# calls "Fast Shutdown mode" wherein new connections are disallowed and any
# in-progress transactions are aborted, allowing PostgreSQL to stop cleanly and
# flush tables to disk.
#
# See https://www.postgresql.org/docs/current/server-shutdown.html for more details
# about available PostgreSQL server shutdown signals.
#
# See also https://www.postgresql.org/docs/current/server-start.html for further
# justification of this as the default value, namely that the example (and
# shipped) systemd service files use the "Fast Shutdown mode" for service
# termination.
#
STOPSIGNAL SIGINT
#
# An additional setting that is recommended for all users regardless of this
# value is the runtime "--stop-timeout" (or your orchestrator/runtime's
# equivalent) for controlling how long to wait between sending the defined
# STOPSIGNAL and sending SIGKILL.
#
# The default in most runtimes (such as Docker) is 10 seconds, and the
# documentation at https://www.postgresql.org/docs/current/server-start.html notes
# that even 90 seconds may not be long enough in many instances.

EXPOSE 5432
CMD ["postgres"]

############################
# coldfront-flavored image #
############################
#
# FROM standard because ColdFront's vector-tiering path needs pgvector.

FROM ${STANDARD_IMAGE} AS coldfront

# Its own ARG: PACKAGE_LIST_FILE is consumed by an inherited stage, which would
# then COPY this list in place of its own.
ARG COLDFRONT_PACKAGE_LIST_FILE
ARG TARGETARCH
ARG POSTGRES_MAJOR_VERSION
ARG PACKAGE_RELEASE_CHANNEL=""

USER root

COPY packagelists/${TARGETARCH}/${COLDFRONT_PACKAGE_LIST_FILE} /usr/share/pgedge/coldfront-packages.txt

RUN --mount=type=secret,id=repo_client_crt \
    --mount=type=secret,id=repo_client_key \
    <<CFEOF
#!/usr/bin/env bash

set -o errexit
set -o pipefail
set -o nounset

# The pgEdge repositories authenticate clients with mutual TLS. BuildKit mounts
# the secrets for this RUN alone and never writes them to a layer; the copies
# pgedge-subscription-manager installs are removed, and the repositories
# disabled again, before this layer is committed. So the image carries no
# credentials and no repository it cannot reach.
trap 'rm -f /etc/pki/pgedge/client.crt /etc/pki/pgedge/client.key; dnf config-manager --set-disabled "pgedge*" >/dev/null 2>&1 || true' EXIT

# A chained stage starts FROM a published parent built before the repositories
# were gated: its pgedge-release predates pgedge-subscription-manager and its
# repository definition is enabled, pointing at a host it can no longer reach.
# Disable those definitions and replace the package first, so neither this
# install nor the channel rewrite below depends on when the parent was built.
dnf config-manager --set-disabled "pgedge*" >/dev/null 2>&1 || true
command -v pgedge-subscription-manager >/dev/null 2>&1 \
    || dnf install -y --disablerepo="pgedge*" \
       https://downloads.pgedge.com/reporpm/pgedge-release-latest.noarch.rpm


# The repo config is inherited from the parent image, which may have been built
# from a different channel, so re-point it here rather than relying on the base
# stage. Idempotent: once rewritten there is no "release" left to match.
if [[ -n "${PACKAGE_RELEASE_CHANNEL}" ]]; then
    sed -i "s|release|${PACKAGE_RELEASE_CHANNEL}|g" /etc/yum.repos.d/pgedge.repo
fi

# Dependencies are dnf's to resolve. No second "dnf update -y": that would move
# ColdFront past its pinned NVR.
pgedge-subscription-manager install /run/secrets/repo_client_crt /run/secrets/repo_client_key --force

xargs dnf install -y --setopt=install_weak_deps=False < /usr/share/pgedge/coldfront-packages.txt
dnf clean all

CFEOF

# Read by coldfront-entrypoint.sh. autoinstall stays off there: the RPM ships
# all four extensions, and with allow_unsigned on it would fetch unsigned code.
ENV COLDFRONT_PRELOAD="pg_duckdb,coldfront"
ENV COLDFRONT_EXTENSION_DIR="/usr/lib/pgedge/coldfront/duckdb-extensions"

COPY coldfront-entrypoint.sh /usr/local/bin/

USER postgres

ENTRYPOINT ["/usr/local/bin/coldfront-entrypoint.sh"]
STOPSIGNAL SIGINT
EXPOSE 5432
CMD ["postgres"]
