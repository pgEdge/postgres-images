# pgEdge Postgres Image Changelog

## Unreleased

- Upgraded Spock to 5.1.0-beta1 in the spock 5 images, built from the staging
  package channel
- Upgraded lolor to 2.0.0-rc2 in the spock 5 and spock 6 images, built from the
  staging package channel. lolor must now be listed in `shared_preload_libraries`:
  without it `CREATE EXTENSION lolor` and every call to a lolor function fail.
  On an existing database, add it and restart, then run
  `ALTER EXTENSION lolor UPDATE` as a superuser with
  `spock.enable_ddl_replication` off (Spock 5 only), on every node; see the lolor 2.0.0
  release notes for the full steps. The compose examples and the image tests
  now preload lolor.

## 2026-12-21

- Upgraded Spock to 5.0.15 in the spock 5 images
- Upgraded ColdFront to 1.0.0 in the coldfront images
- Upgraded pgmq to 1.13.2 and supautils to 4.0.1 in the standard images
- All images set the crypto policy to `DEFAULT:PQ`, so libpq and other TLS
  clients in the image offer hybrid post-quantum key exchange
  (`X25519MLKEM768`) first. PostgreSQL 18 and 19 servers offer it once
  `ssl_groups` lists it, which the PostgreSQL 18 and 19 images now set by
  default to `X25519MLKEM768:X25519:prime256v1` in `postgresql.conf.sample`,
  so new data directories offer hybrid key exchange once `ssl` is on and
  fall back to `X25519` or `P-256` for other clients. All images are
  rebuilt: postgres images at epoch 3 (PostgreSQL 19 at epoch 2) and minimal
  images at epoch 2. The image tests check the policy, and on PostgreSQL 18
  and later a libpq connection to a server that accepts only
  `X25519MLKEM768`, the `ssl_groups` default, and a server on that default
  serving both a hybrid and an `X25519`-only client.
- The coldfront image tags carry the ColdFront version, e.g.
  `18.7-spock5.0.15-coldfront1.0.0-1` and `18-spock5-coldfront1.0.0`, so
  images with different ColdFront versions never share a tag. The tags
  without a version, such as `18-spock5-coldfront`, still point at the latest
  ColdFront. The image tests check that the installed ColdFront matches the
  version in the tag.
- The coldfront images run the archiver, partitioner and compactor with their
  arguments unchanged. The entrypoint no longer renders a config file from
  `COLDFRONT_PG_DSN` and the other `COLDFRONT_*` tool variables, or passes
  `COLDFRONT_CONFIG` as `-config`: since ColdFront 1.0.0-beta3 the tools read
  their configuration from the server, and the injected `-config` sent
  subcommands such as `archiver register` to the default archive run and made
  the compactor exit with an unknown flag. Connect the tools through `--dsn`
  or the libpq environment (`PGHOST`, `PGUSER`, ...) instead of
  `COLDFRONT_PG_DSN`. `COLDFRONT_WAREHOUSE` and `COLDFRONT_LAKEKEEPER` still
  configure the server.

## 2026-11-17

- Added PostgreSQL 19.0 postgres image, and minimal and standard images for
  spock 5 and spock 6. They omit pg_tokenizer and vchord_bm25, which have no
  PG 19 build yet; the tests covering those extensions are skipped on PG 19
  until they ship. No coldfront images for PG 19 yet.
- Rebuilt the PostgreSQL 16, 17 and 18 postgres and spock 5 minimal images to pick up
  OS security fixes (expat, libxml2, krb5, util-linux)
- Upgraded spock 6 images to 6.0.0-beta2 and added spock 6 coldfront images for
  PostgreSQL 16, 17 and 18
- Upgraded pg_stat_monitor to 2.4.1 and pgBackRest to 2.60.1 in standard images
- Upgraded pgAudit to 16.2, 17.2 and 18.1 in the PostgreSQL 16, 17 and 18
  standard images; the PostgreSQL 19 standard images ship pgAudit 19.0
- Upgraded ColdFront to 1.0.0-beta4 in coldfront images

## 2026-11-10

- Upgraded to PostgreSQL 16.16, 17.12, and 18.7
- Upgraded PostGIS to 3.6.4, pgBackRest to 2.60.0, system_stats to 4.1,
  supautils to 4.0.0, pgvector to 0.8.7, and pgmq to 1.13.1 in standard images
- Upgraded Spock to 5.0.14 in the spock 5 images
- Upgraded Snowflake to 2.6.1 in minimal images and safesession to 1.1 in standard images
- Upgraded lolor to 1.2.3 in minimal images
- Bumped Go for the image tests to 1.26.10 for the eMudhra CA distrust (CVE-2026-111943)

## 2025-09-03

- Switched to pgEdge Enterprise Postgres repositories and packages
- Changed the tagging and versioning scheme
  - Images are no longer identified by a single version
  - Every image gets an immutable tag: `pg<major.minor>-spock<major.minor.patch>-<flavor>-<epoch>`
    - For example: `17.6-spock5.0.1-standard-1`
  - The latest image for a given spock major.minor.patch + pg major.minor version gets a mutable tag: `pg<major.minor>-spock<major.minor.patch>-<flavor>`
    - For example: `17.6-spock5.0.1-standard`
  - The latest image for a given spock major version + pg major.minor version gets a mutable tag: `pg<pg major.minor>-spock<major>-<flavor>`
    - `17.6-spock5-standard`
  - The latest image for a given spock major version + pg major version gets a mutable tag: `pg<pg major>-spock<major>-<flavor>`
    - `17-spock5-standard`
- The build now produces two image flavors
  - `minimal` which includes pgEdge PostgreSQL and pgEdge's first-party extensions
  - `standard` which includes everything in minimal as well as:
    - PGAudit
    - PostGIS
    - pgVector
    - pgBackRest
    - Patroni
- The build now uses separate package lists per architecture to allow for
  different package versions/epochs per architecture.

## [5.0.0-1] - 2025-07-15

#### All variants

- Upgraded to Spock 5.0.0

## [4.0.10-4] - 2025-05-08

### Changed

#### pg15 variant

- Upgraded to PostgreSQL 15.13-1

#### pg16 variant

- Upgraded to PostgreSQL 16.9-2

#### pg17 variant

- Upgraded to PostgreSQL 17.5-2

#### All variants

- Install Patroni from `pip` instead of with system package manager
  - The system package manager provides outdated Python dependencies that
    contain several Medium and High CVEs. Installing from `pip` gives us the
    latest compatible package versions and resolves the CVEs.

## [4.0.10-3] - 2025-03-20

### Changed

#### All variants

- Changed host user to `postgres`

## [4.0.10-2] - 2025-02-27

### Changed

#### All variants

- Upgraded Patroni to 4.0.5-1
- Pinned python-json-logger to 3.2.1

### Added

#### All variants

- pgBackRest 2.54.2-1

## [4.0.10-1] - 2025-02-26

### Added

#### pg15 variant

- PostgreSQL 15.12-1

#### pg16 variant

- PostgreSQL 16.8-1

#### pg17 variant

- PostgreSQL 17.4-1

#### All variants

- Spock 4.0.10-1
- Snowflake 2.2-1
- LOLOR 1.2-1
- PostGIS 3.5.2-1
- pgvector 0.8.0-1
- python3-pip 21.3.1-1
- Patroni 4.0.4-1
- python-json-logger >= 2.0.2
