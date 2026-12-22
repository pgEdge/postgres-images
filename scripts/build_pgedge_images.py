#!/usr/bin/env python3

import json
import logging
import os
import re
import subprocess

from dataclasses import dataclass


@dataclass
class Config:
    repo: str
    republish: bool
    dry_run: bool
    no_cache: bool
    only_postgres_version: str
    only_spock_version: str
    only_arch: str
    list_latest_tags: bool

    @staticmethod
    def from_env() -> "Config":
        # See pgedge.mk for documentation on these variables.
        return Config(
            repo=os.getenv("PGEDGE_IMAGE_REPO", "127.0.0.1:5000/pgedge-postgres"),
            republish=(os.getenv("PGEDGE_IMAGE_REPUBLISH", "0") == "1"),
            dry_run=(os.getenv("PGEDGE_IMAGE_DRY_RUN", "0") == "1"),
            no_cache=(os.getenv("PGEDGE_IMAGE_NO_CACHE", "0") == "1"),
            only_postgres_version=os.getenv("PGEDGE_IMAGE_ONLY_POSTGRES_VERSION", ""),
            only_spock_version=os.getenv("PGEDGE_IMAGE_ONLY_SPOCK_VERSION", ""),
            only_arch=os.getenv("PGEDGE_IMAGE_ONLY_ARCH", ""),
            list_latest_tags=(os.getenv("PGEDGE_LIST_LATEST_TAGS", "0") == "1"),
        )


# Flavors that are built FROM another flavor rather than FROM base. Building a
# chained flavor in one graph also runs every ancestor's stage, and each stage
# consumes its own packagelist ARG, so build() has to pass the whole ancestry --
# see PgEdgeImage.package_list_args.
FLAVOR_PARENTS = {"minimal": "postgres", "standard": "minimal", "coldfront": "standard"}

# Built once per major and shared by every spock line: a "-spock…-postgres" tag
# would claim a version the image does not contain.
SPOCK_INDEPENDENT_FLAVORS = {"postgres"}

# The Dockerfile ARG that selects what a chained flavor is built FROM. Emitted
# with each cell so the workflow never has to know these names.
FLAVOR_IMAGE_ARGS = {
    "minimal": "POSTGRES_IMAGE",
    "standard": "MINIMAL_IMAGE",
    "coldfront": "STANDARD_IMAGE",
}

# The Dockerfile ARG each flavor's stage reads its packagelist from.
FLAVOR_LIST_ARGS = {
    "postgres": "POSTGRES_PACKAGE_LIST_FILE",
    "minimal": "PACKAGE_LIST_FILE",
    "standard": "STANDARD_PACKAGE_LIST_FILE",
    "coldfront": "COLDFRONT_PACKAGE_LIST_FILE",
}

@dataclass
class Tag:
    postgres_version: str
    spock_version: str = None
    epoch: int = None
    flavor: str = None
    # Version of the product a flavor adds on top of its parent, such as
    # ColdFront in the coldfront flavor; it follows the flavor name the way the
    # spock version follows "spock", e.g. "coldfront1.0.0".
    flavor_version: str = None

    def __str__(self) -> str:
        tag = f"{self.postgres_version}"

        if self.spock_version:
            tag += f"-spock{self.spock_version}"

        if self.flavor:
            tag += f"-{self.flavor}"
            if self.flavor_version:
                tag += self.flavor_version

        if self.epoch:
            tag += f"-{self.epoch}"

        return tag


@dataclass
class PgEdgeImage:
    postgres_version: str
    spock_version: str
    epoch: int
    is_latest_for_pg_major: bool = False
    is_latest_for_spock_major: bool = False
    flavor: str = ""
    package_release_channel: str = ""
    # See Tag.flavor_version. Empty for flavors that add no versioned product.
    flavor_version: str = ""

    @property
    def postgres_major(self) -> str:
        # Leading digits, so a pre-release version (e.g. "20-beta1") still
        # yields the major the packages and paths use.
        return re.match(r"\d+", self.postgres_version).group()

    @property
    def spock_major(self) -> str:
        return self.spock_version.split(".")[0] if self.spock_version else ""

    def _package_list_for(self, flavor: str) -> str:
        filename = f"pg{self.postgres_version}"

        if flavor not in SPOCK_INDEPENDENT_FLAVORS:
            filename += f"-spock{self.spock_version}"

        if flavor:
            filename += f"-{flavor}"
            if flavor == self.flavor and self.flavor_version:
                filename += self.flavor_version

        return filename + ".txt"

    @property
    def package_list(self) -> str:
        return self._package_list_for(self.flavor)

    @property
    def parent_build_tag(self) -> str:
        """Immutable tag of the flavor this one is chained FROM, or "" if none.

        The per-flavor wave model builds each flavor FROM the image the previous
        wave published, so the stage is never rebuilt on a different runner.

        The parent is addressed by the epoch it was actually published with,
        never by this image's own. An epoch marks a change to one image, so a
        flavor that did not change keeps its epoch while a descendant moves on;
        deriving the parent tag from the child would demand a parent rebuild
        that never happened. Falls back to this image's epoch when the parent
        is not in the table.
        """
        parent = FLAVOR_PARENTS.get(self.flavor)
        if not parent:
            return ""

        spock_version = "" if parent in SPOCK_INDEPENDENT_FLAVORS else self.spock_version
        epoch = parent_epoch(self.postgres_version, spock_version, parent)
        if epoch is None:
            epoch = self.epoch

        return str(
            Tag(
                postgres_version=self.postgres_version,
                flavor=parent,
                spock_version=spock_version,
                epoch=epoch,
            )
        )

    @property
    def ancestry(self) -> list[str]:
        """This flavor and every flavor it is chained FROM, base-most first."""
        chain = [self.flavor]
        while FLAVOR_PARENTS.get(chain[0]):
            chain.insert(0, FLAVOR_PARENTS[chain[0]])
        return chain

    @property
    def package_list_args(self) -> dict[str, str]:
        """One packagelist build-arg per stage in this image's ancestry.

        A single-graph build of a chained flavor runs its ancestors' stages too,
        and each reads its own ARG, so all of them have to be supplied. Args for
        flavors outside the ancestry are sent empty so bake does not carry a
        stale value over from another image.
        """
        chain = self.ancestry
        return {
            arg: (self._package_list_for(flavor) if flavor in chain else "")
            for flavor, arg in FLAVOR_LIST_ARGS.items()
        }

    @property
    def build_tag(self) -> Tag:
        # Immutable tag with epoch
        return Tag(
            postgres_version=self.postgres_version,
            flavor=self.flavor,
            flavor_version=self.flavor_version,
            spock_version=self.spock_version,
            epoch=self.epoch,
        )

    @property
    def extra_tags(self) -> list[Tag]:
        tags = []

        if self.flavor_version:
            # Mutable tags that keep the flavor's product version: the exact
            # line without epoch, and the latest image of the Postgres major
            # and spock major with this version, e.g. 18-spock5-coldfront1.0.0.
            # The version-less tags below then point at the newest version.
            tags.append(
                Tag(
                    postgres_version=self.postgres_version,
                    flavor=self.flavor,
                    flavor_version=self.flavor_version,
                    spock_version=self.spock_version,
                )
            )
            if (
                self.is_latest_for_spock_major
                and self.is_latest_for_pg_major
                and self.spock_version
            ):
                tags.append(
                    Tag(
                        postgres_version=self.postgres_major,
                        flavor=self.flavor,
                        flavor_version=self.flavor_version,
                        spock_version=self.spock_major,
                    )
                )

        # Mutable tag without epoch
        tags.append(
            Tag(
                postgres_version=self.postgres_version,
                flavor=self.flavor,
                spock_version=self.spock_version,
            )
        )

        if self.is_latest_for_spock_major and self.spock_version:
            # Mutable tag without spock minor/patch and epoch
            tags.append(
                Tag(
                    postgres_version=self.postgres_version,
                    flavor=self.flavor,
                    spock_version=self.spock_major,
                )
            )

            if self.is_latest_for_pg_major:
                # Mutable tag without postgres major, spock minor/patch, and epoch
                tags.append(
                    Tag(
                        postgres_version=self.postgres_major,
                        flavor=self.flavor,
                        spock_version=self.spock_major,
                    )
                )
        elif not self.spock_version and self.is_latest_for_pg_major:
            tags.append(Tag(postgres_version=self.postgres_major, flavor=self.flavor))

        return tags

    @property
    def all_tags(self) -> list[Tag]:
        return [self.build_tag, *self.extra_tags]


def make_flavor_images(
    postgres_version: str,
    spock_version: str,
    epochs: dict[str, int],
    is_latest_for_pg_major: bool = False,
    is_latest_for_spock_major: bool = False,
    channels: dict[str, str] = None,
    flavor_versions: dict[str, str] = None,
) -> list[PgEdgeImage]:
    """Build one image per entry in `epochs`, which maps flavor -> epoch.

    The mapping declares both which flavors this spock line has and the epoch
    each one sits on, so a flavor that changed moves while the others keep
    theirs and are not rebuilt. An unknown flavor fails later on its missing
    packagelist rather than silently inheriting someone else's epoch.

    `channels` maps flavor -> package release channel for the flavors that need
    one; anything absent builds from the default (release). It is deliberately
    per flavor rather than per line: the channel is baked into the image, so
    putting a flavor on a non-default channel without also moving its epoch
    would let a rebuild change what an already-published immutable tag contains.

    `flavor_versions` maps flavor -> version of the product that flavor adds,
    e.g. {"coldfront": "1.0.0"}. It goes into the flavor's tags and packagelist
    name, so images with different ColdFront versions never share a tag.
    """
    channels = channels or {}
    flavor_versions = flavor_versions or {}
    return [
        PgEdgeImage(
            postgres_version=postgres_version,
            spock_version=spock_version,
            epoch=epoch,
            is_latest_for_pg_major=is_latest_for_pg_major,
            is_latest_for_spock_major=is_latest_for_spock_major,
            flavor=flavor,
            package_release_channel=channels.get(flavor, ""),
            flavor_version=flavor_versions.get(flavor, ""),
        )
        for flavor, epoch in epochs.items()
    ]


# This is the list of all images that this script will build. Any new images should be
# added to this list.
all_images: list[PgEdgeImage] = [
    # PostgreSQL-only base, one per major; no spock segment.
    PgEdgeImage(
        postgres_version="16.16", spock_version="", epoch=3, flavor="postgres",
        is_latest_for_pg_major=True,
    ),
    PgEdgeImage(
        postgres_version="17.12", spock_version="", epoch=3, flavor="postgres",
        is_latest_for_pg_major=True,
    ),
    PgEdgeImage(
        postgres_version="18.7", spock_version="", epoch=3, flavor="postgres",
        is_latest_for_pg_major=True,
    ),
    PgEdgeImage(
        postgres_version="19.0", spock_version="", epoch=2, flavor="postgres",
        is_latest_for_pg_major=True,
    ),
    # pg16 images
    *make_flavor_images(
        postgres_version="16.16",
        spock_version="5.1.0-beta1",
        epochs={"minimal": 1, "standard": 1, "coldfront": 1},
        channels={"minimal": "staging", "standard": "staging", "coldfront": "staging"},
        flavor_versions={"coldfront": "1.0.0"},
        is_latest_for_pg_major=True,
        is_latest_for_spock_major=True,
    ),
    # pg17 images
    *make_flavor_images(
        postgres_version="17.12",
        spock_version="5.1.0-beta1",
        epochs={"minimal": 1, "standard": 1, "coldfront": 1},
        channels={"minimal": "staging", "standard": "staging", "coldfront": "staging"},
        flavor_versions={"coldfront": "1.0.0"},
        is_latest_for_pg_major=True,
        is_latest_for_spock_major=True,
    ),
    # pg18 images
    *make_flavor_images(
        postgres_version="18.7",
        spock_version="5.1.0-beta1",
        epochs={"minimal": 1, "standard": 1, "coldfront": 1},
        channels={"minimal": "staging", "standard": "staging", "coldfront": "staging"},
        flavor_versions={"coldfront": "1.0.0"},
        is_latest_for_pg_major=True,
        is_latest_for_spock_major=True,
    ),
    # pg19 images. No coldfront line yet: it has no PG 19 build.
    *make_flavor_images(
        postgres_version="19.0",
        spock_version="5.1.0-beta1",
        epochs={"minimal": 1, "standard": 1},
        channels={"minimal": "staging", "standard": "staging"},
        is_latest_for_pg_major=True,
        is_latest_for_spock_major=True,
    ),
    # pg16 spock60 images
    *make_flavor_images(
        postgres_version="16.16",
        spock_version="6.0.0-beta2",
        epochs={"minimal": 3, "standard": 3, "coldfront": 2},
        channels={"minimal": "staging", "standard": "staging", "coldfront": "staging"},
        flavor_versions={"coldfront": "1.0.0"},
        is_latest_for_pg_major=True,
        is_latest_for_spock_major=True,
    ),
    # pg17 spock60 images
    *make_flavor_images(
        postgres_version="17.12",
        spock_version="6.0.0-beta2",
        epochs={"minimal": 3, "standard": 3, "coldfront": 2},
        channels={"minimal": "staging", "standard": "staging", "coldfront": "staging"},
        flavor_versions={"coldfront": "1.0.0"},
        is_latest_for_pg_major=True,
        is_latest_for_spock_major=True,
    ),
    # pg18 spock60 images
    *make_flavor_images(
        postgres_version="18.7",
        spock_version="6.0.0-beta2",
        epochs={"minimal": 3, "standard": 3, "coldfront": 2},
        channels={"minimal": "staging", "standard": "staging", "coldfront": "staging"},
        flavor_versions={"coldfront": "1.0.0"},
        is_latest_for_pg_major=True,
        is_latest_for_spock_major=True,
    ),
    # pg19 spock60 images
    *make_flavor_images(
        postgres_version="19.0",
        spock_version="6.0.0-beta2",
        epochs={"minimal": 3, "standard": 3},
        channels={"minimal": "staging", "standard": "staging"},
        is_latest_for_pg_major=True,
        is_latest_for_spock_major=True,
    ),
]


def parent_epoch(postgres_version: str, spock_version: str, flavor: str) -> int:
    """Epoch the image this one is chained FROM is actually built with.

    Returns None when no such image is defined, letting the caller fall back.
    """
    for image in all_images:
        if (
            image.flavor == flavor
            and image.postgres_version == postgres_version
            and image.spock_version == spock_version
        ):
            return image.epoch
    return None


# Runner label per architecture. arm64 builds go to a native runner rather than
# QEMU on an amd64 host: emulated dnf transactions dominate the build time.
ARCH_RUNNERS = {"amd64": "ubuntu-24.04", "arm64": "ubuntu-24.04-arm"}

FLAVOR_WAVES = ["postgres", "minimal", "standard", "coldfront"]


def emit_matrix(config: "Config") -> None:
    """Print the per-wave build and merge matrices as JSON.

    The workflow consumes this instead of hardcoding the cell list, so the
    matrix and the image definitions above cannot drift apart.

    An image whose immutable tag already carries every requested architecture is
    left out of the build matrix unless republish is set, but stays in the merge
    matrix with needs_build false, so a re-dispatch repairs its mutable tags
    without rebuilding anything.
    """
    arches = [config.only_arch] if config.only_arch else list(ARCH_RUNNERS)
    waves: dict = {}

    for flavor in FLAVOR_WAVES:
        builds: list[dict] = []
        merges: list[dict] = []
        # Job label. A spock-independent flavor has no spock version to name.
        cell = "{major}" if flavor in SPOCK_INDEPENDENT_FLAVORS else "{major}-spock{spock}"

        for image in all_images:
            if image.flavor != flavor or _should_skip_image(image, config):
                continue

            # Every requested architecture, not merely a published tag: an index
            # missing one is rebuilt and reassembled rather than carried forward.
            needs_build = config.republish or not set(arches).issubset(
                published_platforms(config.repo, image.build_tag)
            )
            if not needs_build:
                logging.info(f"{image.build_tag} is already published for {', '.join(arches)}")

            merges.append(
                {
                    "name": cell.format(
                        major=image.postgres_major, spock=image.spock_major
                    ),
                    "build_tag": str(image.build_tag),
                    "extra_tags": [str(t) for t in image.extra_tags],
                    "arches": arches,
                    "needs_build": needs_build,
                }
            )

            if not needs_build:
                continue

            for arch in arches:
                builds.append(
                    {
                        "name": cell.format(
                            major=image.postgres_major, spock=image.spock_major
                        )
                        + f"-{arch}",
                        "runner": ARCH_RUNNERS[arch],
                        "arch": arch,
                        "target": flavor,
                        "build_tag": str(image.build_tag),
                        "postgres_major": image.postgres_major,
                        "package_release_channel": image.package_release_channel,
                        "parent_build_tag": image.parent_build_tag,
                        "parent_image_arg": FLAVOR_IMAGE_ARGS.get(flavor, ""),
                        "package_list_args": image.package_list_args,
                    }
                )

        waves[flavor] = {"build": builds, "merge": merges}

    print(json.dumps(waves))


def validate_images(images: list[PgEdgeImage]):
    all_tags = set()

    for image in images:
        image_tags = set(map(str, image.all_tags))
        overlap = all_tags.intersection(image_tags)
        if len(overlap) != 0:
            invalid = ", ".join(overlap)
            raise ValueError(f"images list produces duplicate tags: {invalid}")
        all_tags.update(image_tags)


def bake_cmd(*args: str) -> list[str]:
    return ["docker", "buildx", "bake", "--file", "pgedge.docker-bake.hcl", *args]


def imagetools_cmd(*args: str) -> list[str]:
    return ["docker", "buildx", "imagetools", *args]

def index_digest(repo: str, tag: str) -> str:
    out = subprocess.check_output(
        imagetools_cmd("inspect", f"{repo}:{tag}", "--format", "{{ printf \"%s\" .Manifest.Digest }}"),
        stderr=subprocess.PIPE,
    )
    return out.decode().strip()

def published_digests(repo: str, tag: Tag) -> set[str]:
    logging.info(f"checking repository {repo} for tag {tag}")

    try:
        out = subprocess.check_output(
            imagetools_cmd("inspect", "--raw", f"{repo}:{tag}"),
            stderr=subprocess.PIPE,
        )
        raw = json.loads(out)
        return set(
            manifest.get("digest")
            for manifest in raw.get("manifests", [])
            if manifest.get("digest") is not None
        )
    except subprocess.CalledProcessError:
        return set()


def published_platforms(repo: str, tag: Tag) -> set[str]:
    """Architectures that have a real image manifest under `tag`.

    Attestation manifests sit alongside them with platform unknown, so the
    presence of a manifest says nothing about coverage: an only-arch run leaves
    a complete-looking index that holds a single architecture.
    """
    try:
        out = subprocess.check_output(
            imagetools_cmd("inspect", "--raw", f"{repo}:{tag}"),
            stderr=subprocess.PIPE,
        )
    except subprocess.CalledProcessError:
        return set()

    platforms = set()
    for manifest in json.loads(out).get("manifests", []):
        arch = manifest.get("platform", {}).get("architecture")
        if arch and arch != "unknown":
            platforms.add(arch)
    return platforms


def build(
    repo: str,
    image: PgEdgeImage,
    dry_run: bool,
    no_cache: bool,
    only_arch: str,
):
    logging.info("building and pushing images")

    if dry_run:
        logging.info("skipping image build")
        return

    if repo.startswith("127.0.0.1"):
        # The buildx builder is its own container, and it doesn't share the host network
        # namespace.
        repo = repo.replace("127.0.0.1", "host.docker.internal")

    bake_args = ["--push"]
    if no_cache:
        bake_args.append("--no-cache")
    if only_arch:
        bake_args.extend(("--set", f"default.platform=linux/{only_arch}"))

    # Start FROM the parent's published image, the way the CI waves do. Left to
    # the Dockerfile default this would be a single-graph build, and bake
    # applies one PACKAGE_RELEASE_CHANNEL to every stage in that graph -- so a
    # flavor on a non-default channel would rebuild its ancestors on that
    # channel too, and publish an image the wave model never produces under the
    # same tag. all_images is ordered base-first and each image is pushed before
    # the next is processed, so the parent is always there by the time we
    # reference it.
    parent_env = {}
    parent = image.parent_build_tag
    parent_arg = FLAVOR_IMAGE_ARGS.get(image.flavor, "")
    if parent and parent_arg:
        parent_env[parent_arg] = f"{repo}:{parent}"

    subprocess.check_output(
        bake_cmd(*bake_args),
        env={
            **os.environ.copy(),
            "PACKAGE_RELEASE_CHANNEL": image.package_release_channel,
            "POSTGRES_MAJOR_VERSION": image.postgres_major,
            **image.package_list_args,
            **parent_env,
            "TAG": f"{repo}:{image.build_tag}",
            "TARGET": image.flavor,
        },
    )


def sign(repo: str, digest: str, dry_run: bool):
    logging.info(f"signing image {repo}:{digest}")

    if dry_run:
        logging.info("skipping image signing")
        return

    subprocess.check_output(
        [
            "cosign",
            "sign",
            "--yes",
            f"{repo}@{digest}",
        ]
    )

def add_tag(repo: str, existing_tag: Tag, new_tag: Tag, dry_run: bool):
    logging.info(
        f"adding new tag {new_tag} to existing manifest with tag {existing_tag}"
    )

    if dry_run:
        logging.info("skipping tag creation")
        return

    subprocess.check_output(
        imagetools_cmd("create", "--tag", f"{repo}:{new_tag}", f"{repo}:{existing_tag}")
    )


def _log_config(config: "Config") -> None:
    if config.dry_run:
        logging.info("dry run enabled. build and publish actions will be skipped.")
    if config.republish:
        logging.info("republish enabled. images will be republished.")
    if config.no_cache:
        logging.info("no cache enabled. images will be built without cache.")
    if config.only_postgres_version:
        logging.info(f"only postgres {config.only_postgres_version} enabled. other images will be skipped.")
    if config.only_spock_version:
        logging.info(f"only spock {config.only_spock_version} enabled. other images will be skipped.")
    if config.only_arch:
        logging.info(f"only arch {config.only_arch} enabled. builds will target linux/{config.only_arch} only.")


def _should_skip_image(image: "PgEdgeImage", config: "Config") -> bool:
    if config.only_postgres_version and image.postgres_version != config.only_postgres_version:
        return True
    # Every spock line depends on the spock-independent base, so a spock filter
    # must not exclude it.
    if (
        config.only_spock_version
        and image.spock_version
        and image.spock_version != config.only_spock_version
    ):
        return True
    return False


def _process_extra_tags(config: "Config", image: "PgEdgeImage", published: set) -> None:
    for tag in image.extra_tags:
        tag_published = published_digests(config.repo, tag)
        if config.republish or tag_published != published:
            add_tag(repo=config.repo, existing_tag=image.build_tag, new_tag=tag, dry_run=config.dry_run)
        else:
            logging.info(f"{tag} is already up-to-date")


def _process_image(config: "Config", image: "PgEdgeImage") -> None:
    published = published_digests(config.repo, image.build_tag)
    if len(published) == 0 or config.republish:
        build(repo=config.repo, image=image, dry_run=config.dry_run, no_cache=config.no_cache, only_arch=config.only_arch)
        if not config.dry_run:
            digest = index_digest(config.repo, image.build_tag)
            sign(repo=config.repo, digest=digest, dry_run=config.dry_run)
            published = published_digests(config.repo, image.build_tag)
        else:
            logging.info("dry run enabled; skipping digest lookup and signing")
    else:
        logging.info(f"{image.build_tag} is already published")
    _process_extra_tags(config, image, published)


def main():
    logging.basicConfig(
        level=logging.INFO,
        format="%(levelname)s: %(message)s",
    )

    config = Config.from_env()

    if config.list_latest_tags:
        print(",".join(get_latest_tags()))
        return

    if os.getenv("PGEDGE_EMIT_MATRIX", "0") == "1":
        validate_images(all_images)
        emit_matrix(config)
        return

    _log_config(config)
    validate_images(all_images)

    for image in all_images:
        if _should_skip_image(image, config):
            logging.info(f"skipping image {image.build_tag}")
            continue
        _process_image(config, image)


def get_latest_tags() -> list[str]:
    """
    Returns a list of the latest immutable tags (with epoch and pg minor version)
    for all images that are marked as latest for their Postgres major version.
    Returns tags in the format: {postgres_version}-spock{spock_version}-{flavor}-{epoch}
    """
    latest_tags = []
    for image in all_images:
        if image.is_latest_for_pg_major:
            # Get the immutable build tag with epoch and full postgres version
            latest_tags.append(str(image.build_tag))
    return latest_tags


if __name__ == "__main__":
    main()
