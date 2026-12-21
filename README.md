# pgEdge Postgres Images

This repository provides build scripts for generating pgEdge Postgres container images supporting Postgres versions 16, 17 and 18.

Images are built from pgEdge Enterprise Postgres packages using a rockylinux9-ubi base image.

Images are published on the [pgEdge Github Container Registry](https://github.com/orgs/pgEdge/packages/container/package/pgedge-postgres).

## Image Flavors

There are currently 2 supported image flavors: `minimal` and `standard`.

Package lists contained under `packagelists` show the exact contents of each image version.

### Minimal Images

Minimal images contain Postgres, and the following extensions:

- Spock
- LOLOR
- Snowflake

### Standard Images

Standard images are based on minimal images, and contain additional extension and tools.

- pgAudit
- PostGIS
- pgVector
- pgEdge Vectorizer
- pg_tokenizer
- vchord_bm25
- pg_vectorize
- pgmq
- pg_cron
- pg_stat_monitor
- Patroni
- pgBackRest
- psycopg2

## Entry Points

The default entry point for this image is based on the official Postgres image entrypoint. Documentation on supported entrypoint behavior is located in the [docker-library/docs repo](https://github.com/docker-library/docs/blob/master/postgres/README.md). Running the container as root is not currently supported.

In addition to the default entry point, Patroni (`/usr/local/bin/patroni`) can also be used as an entrypoint in the standard image.

## Examples

### docker run

To run a single instance you can use this command:

```
docker run --name pgedge-postgres \
  -e POSTGRES_PASSWORD=mypassword \
  -e POSTGRES_USER=admin \
  -e POSTGRES_DB=example_db \
  -p 6432:5432 \
  -d ghcr.io/pgedge/pgedge-postgres:17-spock5-standard
```

You can then log in using `psql` with the following command:

```
docker exec -it pgedge-postgres psql -U admin example_db
```

### docker compose

This repository includes two Docker Compose examples you can try out:

- [Enterprise Example](https://github.com/pgEdge/postgres-images/tree/main/examples/compose/enterprise)

  - This example runs a single Postgres instance using the standard image and initializes extensions.

- [Distributed Example](https://github.com/pgEdge/postgres-images/tree/main/examples/compose/distributed)

  - This example runs two Postgres instances as pgEdge nodes (n1 / n2) with Spock logical replication pre-configured.

## Data Volumes

This image is compatible with Docker volumes and bind mounts. The configuration
for both is similar. Because Postgres requires the data directory to be owned
by the user running the database, the `PGDATA` directory should be specified as
a subdirectory of the volume mount.

By default, this image uses the following approach for volume configuration:

- `/var/lib/pgsql` is the recommended volume mount point
- `/var/lib/pgsql/<pg_major_version>/data` is the default Postgres data directory (`PGDATA`)

An example Docker compose spec that shows this looks like this:

```yaml
pgedge-postgres:
  image: ghcr.io/pgedge/pgedge-postgres:17-spock5-standard
  restart: always
  environment:
    POSTGRES_USER: ${POSTGRES_USER:-admin}
    POSTGRES_PASSWORD: ${POSTGRES_PASSWORD:-password}
    POSTGRES_DB: ${POSTGRES_DB:-example_db}
  volumes:
    - data:/var/lib/pgsql

volumes:
  data:
```

## Image Tags

- Every image will have an immutable tag, `<postgres major.minor>-spock<major.minor.patch>-<flavor>-<epoch>`, e.g. `17.6-spock5.0.0-standard-1`
- Mutable tags also exist for:
  - The latest image for a given Postgres major.minor + spock major version, `pg<postgres major.minor>-spock<major>-<flavor>` , e.g. `17.6-spock5-standard`
  - The latest image for a given Postgres major + spock major version, `pg<postgres major>-spock<major>-<flavor>`, e.g. `17-spock5-standard`
- The coldfront images also carry the ColdFront version after the flavor name,
  the way the spock version follows `spock`. Their immutable tag is
  `<postgres major.minor>-spock<major.minor.patch>-coldfront<version>-<epoch>`,
  e.g. `18.7-spock5.0.15-coldfront1.0.0-1`, and two mutable tags keep the
  version:
  - `<postgres major.minor>-spock<major.minor.patch>-coldfront<version>`, e.g.
    `18.7-spock5.0.15-coldfront1.0.0`
  - `<postgres major>-spock<major>-coldfront<version>`, the latest image with
    that ColdFront version, e.g. `18-spock5-coldfront1.0.0`

  The tags without a version, such as `18-spock5-coldfront`, point at the
  latest ColdFront.

## Post-Quantum TLS

Every image sets the system crypto policy to `DEFAULT:PQ`, so OpenSSL, and
with it libpq, offers the hybrid post-quantum group `X25519MLKEM768` first in
each TLS handshake and falls back to `X25519` with a peer that does not
support it. The images ship OpenSSL 3.5 or later.

| PostgreSQL | As a client (libpq, Spock subscriptions) | As a server |
|---|---|---|
| 18 and 19 | Offers `X25519MLKEM768` | Offers `X25519MLKEM768` once `ssl` is on, falling back to `X25519` or `P-256` |
| 16 and 17 | Offers `X25519MLKEM768` | Not supported: `ssl_ecdh_curve` accepts one classical curve |

A PostgreSQL server chooses its groups from `ssl_groups`, which takes
precedence over the crypto policy. The PostgreSQL 18 and 19 images set it to
`X25519MLKEM768:X25519:prime256v1` in `postgresql.conf.sample`, so every data
directory `initdb` creates from the image, including one created by Patroni or
CloudNativePG, starts with the hybrid group first and the classical groups as
fallback. A data directory created before this default keeps its own
`postgresql.conf`; set `ssl_groups` there, or through your deployment's
PostgreSQL parameters, to enable it.

## Testing

This repository includes a comprehensive test suite to validate Postgres images. The tests verify:
- Default entrypoint functionality
- Patroni entrypoint (standard images only)
- PostgreSQL connectivity and version checks
- Extension availability and functionality (Spock, LOLOR, Snowflake, pgvector, PostGIS, pgaudit)
- pgBackRest installation (standard images only)

### Running Tests Locally

To run tests locally, you'll need:
- Go 1.26.10 or later
- Docker installed and running
- Access to pull the image you want to test

Run the test suite using the Makefile:

```bash
make test-image IMAGE=<image> FLAVOR=<minimal|standard>
```

Example:

```bash
make test-image IMAGE=ghcr.io/pgedge/pgedge-postgres:17-spock5-standard FLAVOR=standard
```

Or run directly with Go:

```bash
cd tests && go run main.go -image <image> -flavor <minimal|standard>
```

### Local Testing Limitations

**Architecture Limitations:** When running tests locally, you can only test images that match your local machine's architecture. For example:
- On an x86_64/amd64 machine, you can only test amd64 images
- On an ARM64 machine, you can only test arm64 images

To test images for multiple architectures, use the GitHub Actions workflow which runs tests on architecture-specific runners:
- `ubuntu-latest` runner (amd64/x86_64 architecture)
- `ubuntu-24.04-arm` runner (arm64 architecture)

### CI/CD Testing

The GitHub Actions workflow (`.github/workflows/test_images.yaml`) can be triggered manually to test images across multiple architectures. The workflow uses specific runner labels to target CPU architectures:
- **amd64/x86_64**: Uses `ubuntu-latest` runner
- **arm64**: Uses `ubuntu-24.04-arm` runner

The workflow accepts:
- **Package Repository**: The container registry repository name
- **Tags**: Comma-separated list of image tags to test
- **Architectures**: Comma-separated list of architectures (`x86,arm` or `amd64,arm64`)

The workflow will automatically test each tag on each specified architecture by mapping the architecture names to the appropriate runner labels.
