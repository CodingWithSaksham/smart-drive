"""Tests for the service configuration.

Every value a setting needs is passed explicitly, so these tests run with no
database, no queue and no object storage.
"""

from __future__ import annotations

import json
import re
import shutil
import subprocess
from pathlib import Path

import pytest
from pydantic import PostgresDsn, SecretStr, ValidationError

from config import Config

pytestmark = pytest.mark.unit

# The service directory: the files below are the ones a deployment is handed,
# and what they say is as much a part of this service as its defaults are.
_SERVICE_ROOT = Path(__file__).resolve().parents[2]

# dlib's own face-recognition tolerance, and the metric it is a distance in.
# dlib's encoder compares un-normalised 128-d vectors by L2 (Euclidean)
# distance, and 0.6 is the figure the library documents for that comparison.
_DLIB_L2_TOLERANCE = 0.6

# The cosine distance at which a box of `tests/data/sample_face.jpg` that holds
# no face reads as that photo's face. Measured rather than assumed: embedding a
# 6x6 grid of boxes that do not overlap the detected face gives 0.108-0.153
# cosine from the photo's real face (30 boxes, all of them above this figure),
# while unrelated unit vectors start at 0.75. This is the smallest of them, and
# it is the bar a cosine tolerance has to sit under: at or above it, a wall
# patch is a match. Recording the measurement here is the point — the shipped
# number's justification is a distance on this fixture, not a conversion.
_MEASURED_IMPOSTOR_FLOOR_COSINE = 0.108


def _shipped_tolerance() -> float:
    """The tolerance the two shipped local-development files carry, as the README quotes it.

    Both files are read, and they must agree: `docker-compose.yml` fills
    `MATCH_MAX_DISTANCE` in from its own default and `.env.example` documents
    the same setting for a host run, so two different numbers would mean the two
    local runs of one service match different people. The regexes are anchored
    on the setting's name rather than on a line number, so a reflowed comment
    does not move what this reads.

    The README's own two copies of the number are read here as well, because
    nothing else can see them: they are prose rather than settings, so a
    recalibrated `.env.example` and `docker-compose.yml` would leave a reader
    told about a tolerance the local run no longer ships. Both are anchored on
    the sentence that describes the figure, so a reflow does not move them, and
    a reworded sentence fails here with what to re-point.
    """
    env_example = (_SERVICE_ROOT / ".env.example").read_text(encoding="utf-8")
    compose = (_SERVICE_ROOT / "docker-compose.yml").read_text(encoding="utf-8")
    readme = (_SERVICE_ROOT / "README.md").read_text(encoding="utf-8")

    documented = re.search(r"^MATCH_MAX_DISTANCE=(\S+)$", env_example, re.MULTILINE)
    defaulted = re.search(r"MATCH_MAX_DISTANCE: \$\{MATCH_MAX_DISTANCE:-(\S+)\}", compose)

    assert documented is not None, ".env.example no longer sets MATCH_MAX_DISTANCE"
    assert defaulted is not None, "docker-compose.yml no longer defaults MATCH_MAX_DISTANCE"
    assert documented.group(1) == defaulted.group(1), (
        "the two shipped local-development runs disagree about the tolerance: "
        f".env.example says {documented.group(1)}, docker-compose.yml says {defaulted.group(1)}"
    )

    quoted = (
        re.search(r"the value a local run ships\s*\(([^)\s]+)\)", readme),
        re.search(r"ships as a placeholder\.\*\*\s*([0-9.]+) is a development value", readme),
    )
    for match in quoted:
        assert match is not None, (
            "README.md no longer quotes the shipped tolerance in one of the two places it "
            "describes it, so the number a reader is given there is no longer read by anything"
        )
        assert match.group(1) == documented.group(1), (
            f"README.md quotes {match.group(1)} where .env.example and docker-compose.yml "
            f"ship {documented.group(1)}"
        )
    return float(documented.group(1))


def _compose() -> str:
    return (_SERVICE_ROOT / "docker-compose.yml").read_text(encoding="utf-8")


def _env_example() -> str:
    return (_SERVICE_ROOT / ".env.example").read_text(encoding="utf-8")


# The files the dev chain starts, by the rule CLAUDE.md states: the root compose
# file plus each service's own, chained one at a time under the project
# `smartdrive`. A service's test stack (`docker-compose.test.yml`) is
# deliberately not in that set — it runs from its own directory — and is read
# separately below, because the project name a file resolves to is exactly what
# decides whether two files can collide.
_REPO_ROOT = _SERVICE_ROOT.parents[1]


def _compose_files() -> list[Path]:
    root = _REPO_ROOT / "docker-compose.yml"
    return [root, *sorted((_REPO_ROOT / "services").glob("*/docker-compose.yml"))]


def _compose_test_files() -> list[Path]:
    return sorted((_REPO_ROOT / "services").glob("*/docker-compose.test.yml"))


def _compose_names(path: Path) -> dict[str, set[str]]:
    """The service and volume names a compose file declares at its top level.

    Read as text rather than parsed: PyYAML is not in the pinned, frozen
    dependency set the suites run on, so the shape is taken from the file itself
    rather than from a fixed indent — the outermost indentation is the top
    level, and a section's entries are the lines immediately inside it, however
    deep an editor put them. Everything else in these files is a comment, an
    anchor, or a block nested inside a service, and none of those is a name the
    repository resolves.

    An empty answer is never returned quietly. Reading a file as declaring no
    name at all is a parse that failed, not a file that declares nothing: this
    helper used to take two-space entries as given, so a reindented file emptied
    both sets and every caller's comparison against it passed while comparing
    nothing. Saying so here is what makes that a failure rather than a silent
    loss of the property being tested.
    """
    significant = [
        (len(line) - len(line.lstrip()), line.strip())
        for line in path.read_text(encoding="utf-8").splitlines()
        if line.strip() and not line.lstrip().startswith("#")
    ]
    top = min((indent for indent, _ in significant), default=0)

    names: dict[str, set[str]] = {"services": set(), "volumes": set()}
    section: str | None = None
    entry_indent: int | None = None
    for indent, text in significant:
        if indent == top:
            key = text.partition(":")[0].strip()
            section = key if key in names else None
            entry_indent = None
            continue
        if section is None:
            continue
        if entry_indent is None:
            # Whatever this file writes its first entry at is where its entries
            # are; a service's own keys and list items are deeper than that.
            entry_indent = indent
        if indent != entry_indent:
            continue
        entry = text.partition(":")[0].strip()
        if entry and not entry.startswith("-"):
            names[section].add(entry)

    assert names["services"] or names["volumes"], (
        f"{path} could not be parsed: it read as declaring no service and no volume, so every "
        "comparison against its names would pass without testing anything"
    )
    return names


def _comment_above_env(name: str) -> str:
    """The comment block immediately above a setting in ``.env.example``.

    Anchored on the setting's name rather than on a line number, so a reflowed
    comment does not move what this reads. Blank lines are stepped over on the
    way up rather than read as the end of the block: a blank line between the
    prose and the setting is a legitimate edit, and stopping there would report
    the prose missing when it is present and merely separated — a failure
    message pointing at the wrong file, or at the wrong cause.
    """
    lines = _env_example().splitlines()
    start = next(index for index, line in enumerate(lines) if line.startswith(f"{name}="))
    block: list[str] = []
    for line in reversed(lines[:start]):
        if not line.strip():
            continue
        if not line.startswith("#"):
            break
        block.append(line)
    return "\n".join(reversed(block))


def test_the_shipped_allow_list_holds_the_bucket_the_job_contract_names() -> None:
    """The allow-list and the contract's own example are read, not remembered.

    A bucket outside ``s3_allowed_buckets`` is a permanent refusal, so the wrong
    name here is not a wrong answer to one message: the consumer publishes a
    terminal failure and deletes, every event photo is dropped on its first
    delivery, and the DLQ the alarm is built on stays empty. The name shipped
    here was ``smartdrive-photos``, which no producer sends — and it was wrong in
    the one place a developer would never look, because the deployment's own
    fixture and every integration test use the contract's name.

    The bucket is taken from ``schemas/fixtures/job_valid.json``, the contract's
    valid example, so this cannot drift from the producer's side either: whoever
    changes the bucket changes the fixture, and this fails with the name to
    change.
    """
    contract = json.loads(
        (_SERVICE_ROOT / "schemas" / "fixtures" / "job_valid.json").read_text(encoding="utf-8")
    )
    bucket = contract["bucket"]

    documented = re.search(r"^S3_ALLOWED_BUCKETS=(\[.*\])$", _env_example(), re.MULTILINE)
    in_compose = re.search(r"S3_ALLOWED_BUCKETS: '\$\{S3_ALLOWED_BUCKETS:-(\[.*\])\}'", _compose())

    assert documented is not None, ".env.example no longer sets S3_ALLOWED_BUCKETS"
    assert in_compose is not None, "docker-compose.yml no longer defaults S3_ALLOWED_BUCKETS"
    assert bucket in json.loads(documented.group(1)), (
        f".env.example's allow-list refuses {bucket!r}, the bucket the job contract names"
    )
    assert bucket in json.loads(in_compose.group(1)), (
        f"docker-compose.yml's allow-list refuses {bucket!r}, the bucket the job contract names"
    )


def test_the_audience_this_service_requires_is_the_one_auth_stamps() -> None:
    """``aud`` is an agreement between two deployments, and this is where both halves meet.

    auth-service mints ``JWT_AUDIENCE`` (``smartdrive`` by default) into every
    token it signs, and this service refuses a token that names anything else —
    or names nothing at all. A value that drifted on either side is therefore
    every authenticated request answered 401, while both services' own suites
    stay green: each is self-consistent, and nothing but this reads both. So the
    producer's default is taken from its source rather than remembered, anchored
    on the environment lookup it is written in.
    """
    source = (
        _REPO_ROOT / "services" / "auth-service" / "internal" / "config" / "config.go"
    ).read_text(encoding="utf-8")

    stamped = re.search(r'getEnv\("JWT_AUDIENCE", "([^"]+)"\)', source)
    assert stamped is not None, "auth-service no longer defaults JWT_AUDIENCE in config.go"

    assert build_config().jwt_audience == stamped.group(1)


def test_the_shipped_dsn_names_something_this_service_own_files_provide() -> None:
    """A default that does not resolve is a deployment that never starts.

    A container run loads both of this directory's compose files — this one and
    ``docker-compose.test.yml`` — so a hostname either of them provides resolves,
    and nothing else's does. That is the property: the name has to be this
    service's own. The alternative that *does* answer on the shared networks is
    the Go services' plain ``postgres``, which has no ``vector`` extension, and
    connecting and then failing every vector query is worse than not connecting.

    Either file may be the one that provides it: this assertion used to require
    ``docker-compose.yml`` itself to declare the service, which was true only
    while that file carried the database inline. It now lives in the test file,
    which the container run loads beside this one.
    """
    default = re.search(r"POSTGRES_DSN: \$\{POSTGRES_DSN:-(\S+)\}", _compose())
    assert default is not None, "docker-compose.yml no longer defaults POSTGRES_DSN"

    host = str(PostgresDsn(default.group(1)).hosts()[0]["host"])
    ours = [
        path.name
        for path in (
            _SERVICE_ROOT / "docker-compose.yml",
            _SERVICE_ROOT / "docker-compose.test.yml",
        )
        if host in _compose_names(path)["services"]
    ]

    assert ours, (
        f"the default DSN points at {host!r}, which neither of this service's compose files "
        "declares a service for"
    )


def test_no_setting_a_developer_writes_into_env_is_silently_ignored() -> None:
    """Compose interpolates only the names a file mentions; ``env_file`` is the rest.

    This is the defect the anchor had: ten of the settings ``.env.example``
    documents were named there, and everything else a developer wrote into
    ``.env`` was dropped on the floor — raising ``MAX_IMAGE_SIZE_MB`` still
    refused at 20 MiB, and changing the detector or the jitter count changed
    what the recorded identity claimed without changing what the process ran.
    The invariant is the closure: every setting this service has is either named
    in the anchor or carried by an ``env_file`` entry, and there is no third
    case in which a setting is quietly ignored.

    ``required: false`` is part of the assertion on purpose — a deployment
    supplies its settings through the environment, has no ``.env``, and must not
    be stopped by a file that does not exist.
    """
    compose = _compose()
    named = set(re.findall(r"^  ([A-Z][A-Z0-9_]*):", compose, re.MULTILINE))
    unnamed = {field.upper() for field in Config.model_fields} - named

    assert unnamed, "the anchor names every setting, so this test proves nothing any more"
    assert re.search(r"(?m)^\s+env_file:\n(?:\s*- path: \.env\n\s+required: false\n)", compose), (
        "the anchor does not hand the containers a .env: "
        f"{sorted(unnamed)} can only be set from the shell"
    )


def test_the_host_run_commands_the_readme_prints_generate_a_working_env(tmp_path: Path) -> None:
    """The README's host-run command is executed here, not read.

    ``.env.example`` ships with the container block active and the host block
    commented out, so the plain copy the README used to print produced a file
    naming compose services that do not resolve from the host — while the prose
    around it presented that file as the working one. Following the commands
    literally failed at the first one that reads a setting: `alembic` exited 1 on
    `failed to resolve host 'face-recognition-postgres'`. The block that replaced
    it is shell, and shell printed in a document is a claim nothing compiles, so
    it is run here against the real ``.env.example`` and the file it produces is
    read back: each of the six settings a host run has to reach over a published
    port is set once, to `localhost`, and no compose service name survives as an
    active setting. A marker or a setting name that moves in either file fails
    here rather than silently handing a reader a `.env` that cannot connect.
    """
    readme = (_SERVICE_ROOT / "README.md").read_text(encoding="utf-8")
    marker = "Then a `.env` whose values point at those ports."
    assert marker in readme, "the README no longer has a host-run .env section to read"

    block = re.search(r"```bash\n(.*?)```", readme.split(marker, 1)[1], re.DOTALL)
    assert block is not None, "the README's host-run .env section prints no command"

    shutil.copy(_SERVICE_ROOT / ".env.example", tmp_path / ".env.example")
    completed = subprocess.run(
        ["bash", "-c", block.group(1)], cwd=tmp_path, capture_output=True, text=True
    )
    assert completed.returncode == 0, completed.stderr

    active: dict[str, list[str]] = {}
    for name, value in re.findall(
        r"(?m)^([A-Z][A-Z0-9_]*)=(\S*)$", (tmp_path / ".env").read_text(encoding="utf-8")
    ):
        active.setdefault(name, []).append(value)

    for name in (
        "POSTGRES_DSN",
        "SQS_JOB_QUEUE_URL",
        "SQS_RESULTS_QUEUE_URL",
        "SQS_ENDPOINT_URL",
        "B2_ENDPOINT_URL",
        "JWKS_URL",
    ):
        assert len(active.get(name, [])) == 1, (
            f"the host-run .env sets {name} {len(active.get(name, []))} times; the block switch "
            "left the container value active beside the host one"
        )
        assert "localhost" in active[name][0], (
            f"the host-run .env points {name} at {active[name][0]!r}, which does not resolve "
            "from the host the command is printed for"
        )

    uncommented = "\n".join(value for values in active.values() for value in values)
    for service in ("face-recognition-postgres", "localstack:", "auth-service:"):
        assert service not in uncommented, (
            f"{service!r} is an active setting in the host-run .env: the container block's "
            "value is still uncommented beside the host one"
        )


def test_the_shipped_stack_points_object_storage_at_the_same_place_as_the_queue() -> None:
    """The worker's S3 client needs an endpoint, and it is the same one SQS gets.

    ``AWS_ACCESS_KEY_ID``, ``AWS_SECRET_ACCESS_KEY`` and a region are not an
    endpoint, and a client built without one talks to real AWS S3: with
    LocalStack's ``test``/``test`` those credentials are refused by an account
    that was never ours, so the local stack indexed nothing (and, before the
    credential-refusal fix, discarded the message as well). Both settings name
    the LocalStack this stack starts, so the assertion is that they agree — not
    that a particular literal appears — and that the endpoint is on the worker
    rather than in the shared anchor, where a local default would point a
    deployment's API at LocalStack.
    """
    compose = _compose()

    sqs = re.search(r"SQS_ENDPOINT_URL: \$\{SQS_ENDPOINT_URL:-(\S+)\}", compose)
    b2 = re.search(r"B2_ENDPOINT_URL: \$\{B2_ENDPOINT_URL:-(\S+)\}", compose)

    assert sqs is not None, "docker-compose.yml no longer defaults SQS_ENDPOINT_URL"
    assert b2 is not None, (
        "the worker is built with no object-storage endpoint: its S3 fetches go to real AWS"
    )
    assert b2.group(1) == sqs.group(1), (
        f"object storage points at {b2.group(1)} while the queue points at {sqs.group(1)}; "
        "they are the same LocalStack"
    )

    anchor = compose.split("x-face-recognition:", 1)[1].split("env_file:", 1)[0]
    assert "B2_ENDPOINT_URL" not in anchor, (
        "the endpoint override sits in the shared anchor, so a deployment's API would be "
        "pointed at LocalStack by default"
    )


def test_the_shipped_tolerance_is_a_cosine_figure_for_the_metric_the_index_uses() -> None:
    """The tolerance is a distance *in* a metric, and the metric is read here, not assumed.

    The defect this pins is a unit error, and a unit error is invisible to a test
    that only knows the number: 0.6 is a defensible tolerance in the metric dlib
    measured it in and an indefensible one in this service's, and the same
    literal passes a check written for either. So the metric comes first — from
    the schema that declares the index, so that changing the index to
    ``vector_l2_ops`` fails here rather than silently re-scaling every distance —
    and the shipped figure is then held to it.

    For unit vectors ``cosine = L2² / 2``, so dlib's 0.6 is 0.18 here. The
    shipped figure must be below both that conversion and the measured impostor
    floor: the floor is what the conversion alone does not clear, and the reason
    the shipped placeholder is not a converted number. This asserts the shipped
    *placeholder*, which is what the repository hands a developer — a deployment
    sets its own tolerance from its own data, and nothing here bounds that.
    """
    models = (_SERVICE_ROOT / "database" / "models.py").read_text(encoding="utf-8")

    # The premise, from the schema rather than from this test's memory.
    assert "vector_cosine_ops" in models
    assert "vector_l2_ops" not in models

    shipped = _shipped_tolerance()

    # Not dlib's figure carried across: an L2 tolerance is a much looser cosine
    # one, and this is the assertion that fails if the number is simply the old
    # one again.
    assert shipped < _DLIB_L2_TOLERANCE
    # Not the conversion either. 0.18 is dlib's own operating point translated
    # exactly, and it is measured to admit a background crop of the photo's own
    # face (0.108-0.153), which is the failure the unit error produced.
    assert shipped < _MEASURED_IMPOSTOR_FLOOR_COSINE
    # And not so strict that it matches nobody: a non-positive tolerance is not a
    # policy, it is a service that never answers.
    assert shipped > 0


def test_no_name_this_service_runs_under_is_a_name_another_compose_file_owns() -> None:
    """A compose name is global in its project, and two of these files can share one.

    A *service* name is global in its compose project, and a container run loads
    both of this service's files into the repository's project alongside every
    sibling — so a name either of them claims is a name claimed there. Two
    definitions under one name reconcile to whichever ran last, which is how the
    Go services' ``postgres`` nearly became this service's pgvector one, on a
    different volume, with their database coming back empty. A *volume* name
    shared with a file that resolves to the same project is quieter and worse:
    the two containers mount one data directory and nothing reports it. That is
    the state ``pgdata`` was in — this file and ``docker-compose.test.yml`` both
    declared it while both resolved to the project named after this directory.

    So neither file may claim a service name a sibling claims, and the volumes
    this service's two stacks declare must be declared once each in the whole
    repository. ``pgdata`` stays the test stack's, which is why nothing else may
    claim it: re-adding it to this file, or adding it to a sibling's, fails here.

    Both files are read, and that is the fix this test needed: it used to check
    only ``docker-compose.yml``, so the ``postgres`` collision — which lived in
    the test file — passed it green while describing exactly that defect.
    """
    this_file = _SERVICE_ROOT / "docker-compose.yml"
    test_file = _SERVICE_ROOT / "docker-compose.test.yml"
    mine = _compose_names(this_file)
    theirs = _compose_names(test_file)

    started_beside = set().union(
        *(_compose_names(path)["services"] for path in _compose_files() if path != this_file)
    )
    shared = (mine["services"] | theirs["services"]) & started_beside
    assert not shared, (
        f"{sorted(shared)} is a service name another compose file declares in the same "
        "project: one project, one meaning per name"
    )

    ours = mine["volumes"] | theirs["volumes"]
    declared_by: dict[str, set[str]] = {}
    for path in [*_compose_files(), *_compose_test_files()]:
        for name in _compose_names(path)["volumes"]:
            declared_by.setdefault(name, set()).add(str(path.relative_to(_REPO_ROOT)))

    for name in sorted(ours):
        where = sorted(declared_by.get(name, set()))
        assert len(where) == 1, (
            f"the volume {name!r} is declared by {where}: two files that resolve to one "
            "compose project share one data directory by name"
        )


def test_the_postgres_dsn_prose_names_the_file_that_defines_its_host() -> None:
    """The comment above the DSN must say where the name comes from, and both halves are true.

    ``.env.example`` is the file a developer copies to ``.env``, so its prose is
    read as fact, and it has been wrong in both directions: it once named the test
    stack for a name ``docker-compose.yml`` defined itself, and then named
    ``docker-compose.yml`` for a name the test stack provides. The defining file
    is found here rather than hardcoded, so a name that moves moves the sentence
    with it.
    """
    dsn = re.search(r"^POSTGRES_DSN=(\S+)$", _env_example(), re.MULTILINE)
    assert dsn is not None, ".env.example no longer sets POSTGRES_DSN"
    host = str(PostgresDsn(dsn.group(1)).hosts()[0]["host"])

    defining = [
        path.name
        for path in [*_compose_files(), *_compose_test_files()]
        if host in _compose_names(path)["services"]
    ]
    assert defining, f"the shipped DSN names {host!r}, a service no compose file defines"

    cited = _comment_above_env("POSTGRES_DSN")
    assert cited, (
        "no comment block was found above POSTGRES_DSN in .env.example, so nothing was read "
        "about where the name comes from"
    )
    for name in defining:
        assert name in cited, (
            f"the comment above POSTGRES_DSN does not mention {name}, which is part of how "
            f"the name {host!r} is reached"
        )


def test_the_contract_says_the_compose_file_creates_the_queues_it_provisions() -> None:
    """The queue's provenance is checked against the file rather than trusted.

    ``docs/contracts.md`` argues that the redrive policy is required rather than a
    preference, and its evidence ended with "``docker-compose.yml`` only points at
    the queue URL, so the queue itself is created by whoever builds the
    environment" — true when it was written, false from the commit that added the
    ``localstack-init`` service. The document is what a producer reads, so the
    assertion is positive: a compose file that runs ``sqs create-queue`` is a
    compose file the document has to credit with creating them.

    The command is matched as a command — ``awslocal`` at the start of a line,
    the way the file runs it — rather than as the phrase anywhere in the file.
    A comment carrying the words ``sqs create-queue`` creates no queue, so a
    substring test over the whole file would keep passing while the composition
    no longer provisions anything.
    """
    compose = (_SERVICE_ROOT / "docker-compose.test.yml").read_text(encoding="utf-8")
    document = (_SERVICE_ROOT / "docs" / "contracts.md").read_text(encoding="utf-8")

    assert re.search(r"(?m)^[ \t]*awslocal sqs create-queue --queue-name \S+", compose), (
        "docker-compose.test.yml no longer runs `awslocal sqs create-queue`, so this test "
        "proves nothing any more: a comment naming the command would not create a queue"
    )
    assert "localstack-init" in document, (
        "docker-compose.test.yml creates the queues in its localstack-init service; "
        "docs/contracts.md does not say so"
    )


# Values for every setting that has no default in code, so a test can omit
# exactly the field it is exercising.
REQUIRED = {
    "jwks_url": "http://auth/.well-known/jwks.json",
    "match_max_distance": 0.6,
    "match_neighbours": 5,
    # The retroactive scan's tolerance is required like the forward one, and it
    # is a different number on purpose: the reverse direction compares one face
    # against every stored face, so the deployment owns its calibration too.
    "retroactive_max_distance": 0.19,
    "s3_allowed_buckets": ["smartdrive-photos"],
    "sqs_job_queue_url": "http://sqs/jobs",
    "sqs_results_queue_url": "http://sqs/results",
}

# Env var names are the bare uppercase field names (pydantic-settings default).


def build_config(**overrides: object) -> Config:
    """Build a Config from explicit values, independent of the process environment."""
    return Config(_env_file=None, **{**REQUIRED, **overrides})


def required_without(*omitted: str) -> dict[str, object]:
    return {key: value for key, value in REQUIRED.items() if key not in omitted}


@pytest.fixture(autouse=True)
def clean_env(monkeypatch: pytest.MonkeyPatch) -> None:
    """Drop ambient settings, so each test proves what it claims.

    ``tests/conftest.py`` supplies these for the session; without this fixture an
    exported setting would satisfy a field and turn a default-value assertion
    into a statement about the developer's shell.
    """
    for field in Config.model_fields:
        monkeypatch.delenv(field.upper(), raising=False)


def test_postgres_dsn_uses_the_psycopg_driver() -> None:
    dsn = build_config().postgres_dsn

    assert dsn.scheme == "postgresql+psycopg"
    assert "asyncpg" not in str(dsn)
    assert dsn.hosts()[0]["host"] == "postgres"
    assert dsn.path == "/smartdrive"


def test_postgres_password_is_absent_from_repr() -> None:
    # The default DSN's password is also its username ("smartdrive"), so a
    # distinct password is what proves the redaction.
    cfg = build_config(postgres_dsn="postgresql+psycopg://user:s3cr3t@db:5432/smartdrive")

    assert "s3cr3t" not in repr(cfg)
    # The rest of the DSN stays readable, so repr(config) is still useful.
    assert "user:**********@db:5432/smartdrive" in repr(cfg)


@pytest.mark.parametrize(
    "missing",
    [
        "match_max_distance",
        "match_neighbours",
        "retroactive_max_distance",
        "sqs_job_queue_url",
    ],
)
def test_settings_without_defaults_are_required(missing: str) -> None:
    with pytest.raises(ValidationError, match=missing):
        Config(_env_file=None, **required_without(missing))


def test_the_scan_ceiling_defaults_where_the_tolerance_beside_it_does_not() -> None:
    """One of the scan's two settings may have a default and the other may not.

    The ceiling bounds what one registration may cost and is the same number for
    every deployment's answer quality, so a default is a decision nothing has to
    make. The tolerance decides who matches whom and is calibrated from a
    deployment's own data — the reverse direction compares one face against every
    face ever stored, so the forward setting is not evidence for it — which is why
    it is required and its absence is a startup failure.
    """
    assert build_config().retroactive_max_probes == 1_000_000


def test_match_settings_are_read_from_the_environment(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("MATCH_MAX_DISTANCE", "0.42")
    monkeypatch.setenv("MATCH_NEIGHBOURS", "7")

    cfg = Config(_env_file=None, **required_without("match_max_distance", "match_neighbours"))

    assert cfg.match_max_distance == 0.42
    assert cfg.match_neighbours == 7


@pytest.mark.parametrize(
    ("field", "expected"),
    [("max_image_size_mb", 20), ("max_image_pixels", 50_000_000)],
)
def test_image_limits_are_positive(field: str, expected: int) -> None:
    limit = getattr(build_config(), field)

    assert limit > 0
    assert limit == expected


def test_the_image_size_limit_is_the_same_number_in_bytes() -> None:
    """The API's upload and the worker's fetch are bounded by one setting.

    Both read image bytes and both apply a cap; the cap is expressed here once so
    the two cannot be given different numbers, which is exactly what happened
    when the storage adapter carried its own literal.
    """
    cfg = build_config(max_image_size_mb=50)

    assert cfg.max_image_size_bytes == 50 * 1024 * 1024
    assert build_config().max_image_size_bytes == 20 * 1024 * 1024


def test_the_identity_is_the_three_fields_the_index_is_keyed_by() -> None:
    """The triple every writer and reader of the index passes, derived once.

    Six sites used to compose these three by hand, and a component added to some
    of them is the quietest failure this service has: two pipelines' vectors rank
    against each other and every distance still looks ordinary. So what is
    asserted is the composition itself — the raw base is not what a row records,
    and the two knobs that move the encoding are inside the string the index is
    queried with. The keys are the parameter names the repositories take, which
    is what makes ``**settings.identity`` a call site.
    """
    identity = build_config(
        face_model_name="arcface_r100",
        face_model_version="3.1",
        face_preprocessing_version="2.0",
        face_detection_model="cnn",
        num_jitters=4,
    ).identity

    assert identity == {
        "model_name": "arcface_r100",
        "model_version": "3.1",
        "preprocessing_version": "2.0+det=cnn+jit=4",
    }


def test_secret_settings_are_secret_and_absent_from_repr() -> None:
    cfg = build_config(
        b2_access_key_id="application-key-id",
        b2_secret_access_key="application-key-value",  # noqa: S106 — a literal to look for
    )

    assert isinstance(cfg.b2_secret_access_key, SecretStr)
    assert cfg.b2_secret_access_key.get_secret_value() == "application-key-value"
    assert "application-key-value" not in repr(cfg)


def test_a_half_set_b2_credential_pair_is_refused_at_configuration() -> None:
    """One half of a credential pair is not a credential set, so it is a refusal.

    Both accidents this refuses were real, and each failed somewhere less useful
    than here: an access key with an empty secret reached aiobotocore as a
    partial pair (``PartialCredentialsError`` on every call, for ever), and a
    secret with no access key signed with an empty key id. Neither can be
    repaired by a retry, and neither is a thing a deployment meant. Falling back
    to the ``AWS_*`` chain from a half-written pair would be the guess this
    module refuses to make everywhere else — the request would be signed with
    somebody else's key and the refusal would be about them.
    """
    with pytest.raises(ValidationError, match="b2_secret_access_key"):
        build_config(b2_access_key_id="key-id")


def test_the_refusal_for_a_half_set_pair_names_the_fields_and_not_their_values() -> None:
    """The message is the one place a credential could reach a log, so it carries none.

    Every other setting is rendered by pydantic when it is refused, which is why
    ``hide_input_in_errors`` is set on this model; this refusal is written by hand,
    so the same rule has to be kept by hand.
    """
    secret = "s3cr3t-application-key"  # noqa: S105 — a literal to look for

    with pytest.raises(ValidationError) as raised:
        build_config(b2_access_key_id="key-id", b2_secret_access_key="")

    assert "b2_secret_access_key" in str(raised.value) or "b2_access_key_id" in str(raised.value)
    assert secret not in str(raised.value)
    assert "key-id" not in str(raised.value)


@pytest.mark.parametrize("empty", ["", None])
def test_an_empty_b2_credential_is_read_as_unset(empty: str | None) -> None:
    """The accident ``.env.example`` warns about is forgiven rather than fatal.

    ``B2_ACCESS_KEY_ID=`` and ``B2_SECRET_ACCESS_KEY=`` are how a hand-edited
    ``.env`` says "not configured"; the file's own warning is that the *pair* has
    to be absent rather than empty, and an empty value on both halves means the
    same thing as an absent one. It is also the documented way to say "use the
    ``AWS_*`` chain", so it must not be an error — and it must not reach the SDK
    as an empty-string credential, which is a different and worse thing than an
    absent one.
    """
    cfg = build_config(b2_access_key_id=empty, b2_secret_access_key=empty)

    assert cfg.b2_access_key_id is None
    assert cfg.b2_secret_access_key is None


def test_allowed_buckets_are_required() -> None:
    with pytest.raises(ValidationError, match="s3_allowed_buckets"):
        Config(_env_file=None, **required_without("s3_allowed_buckets"))


def test_allowed_buckets_cannot_be_empty() -> None:
    with pytest.raises(ValidationError, match="s3_allowed_buckets"):
        build_config(s3_allowed_buckets=[])


def test_an_empty_audience_is_refused_rather_than_read_as_a_value(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """``JWT_AUDIENCE=`` is the form auth-service's own template calls safe, and it is not here.

    auth-service's ``getEnv`` reads a set-but-empty variable as unset, so an
    operator who writes ``JWT_AUDIENCE=`` there still gets ``smartdrive`` stamped
    into every token, and its ``.env.example`` says so in as many words.
    ``pydantic-settings`` does the opposite with the same variable —
    ``env_ignore_empty`` defaults to false, so the value read here is ``""``. An
    empty audience is not what that operator meant: it is ``aud`` claimed for
    nobody, which PyJWT refuses for every token auth-service mints, since a
    matching audience has to be a non-empty one. The failure is a 401 on every
    authenticated request with nothing failing at boot, on one service only,
    while both suites stay green.

    So the empty value is refused where every other unusable setting is refused:
    at configuration, before the process serves anything.
    """
    monkeypatch.setenv("JWT_AUDIENCE", "")

    with pytest.raises(ValidationError, match="jwt_audience"):
        build_config()


def test_config_is_frozen() -> None:
    cfg = build_config()

    with pytest.raises(ValidationError):
        cfg.worker_concurrency = 8


def test_worker_and_model_settings_have_defaults() -> None:
    cfg = build_config()

    assert cfg.worker_concurrency == 4
    assert cfg.log_level == "INFO"
    assert cfg.sqs_region == "us-east-1"
    assert cfg.sqs_max_messages == 10
    assert cfg.sqs_wait_time_seconds == 20
    assert cfg.sqs_visibility_timeout_seconds == 60
    assert cfg.face_model_name == "dlib_face_recognition_resnet_model_v1"
    assert cfg.face_model_version == "1.0"
    assert cfg.face_preprocessing_version == "1.0"
    assert cfg.face_detection_model == "hog"
    assert cfg.num_jitters == 1


def test_module_singleton_is_importable() -> None:
    from config import config

    assert isinstance(config, Config)
