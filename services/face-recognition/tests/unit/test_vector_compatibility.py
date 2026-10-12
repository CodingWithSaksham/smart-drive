"""The vector identity and the vector width, across every layer that must agree on them.

One question holds this module together: can two parts of this service disagree
about *which* vectors they are comparing — the identity triple
(``model_name``/``model_version``/``preprocessing_version``) and the width of the
vector — without anything noticing? A registration writes a vector under one
identity and the event path queries the index under another, and the result is
the quietest failure this service can produce: a cosine distance between vectors
from two encodings is still a number, so an index that mixed them would answer
with confident, meaningless matches. No module owns both ends — the write
happens in the signup flow and the query in the matching stage, and neither
imports the other — so a test inside either one measures only its own half.

Four things are deliberately **not** re-asserted here, because each layer's own
module already measures its end of the path against the real thing:

* that ``nearest_users`` filters on the triple, orders by cosine distance and
  raises ``IncompatibleVectorError`` when the table holds rows but none of the
  requested identity — real pgvector, ``tests/integration/test_repositories.py``
  (Task 5);
* that ``match_faces`` forwards the configured triple and lets the repository's
  error travel untouched, with no partial result — ``tests/unit/indexer/test_matching.py``
  (Task 12);
* that the consumer classifies that error as permanent, publishes a terminal
  result under the code ``incompatible_vector`` and deletes the message —
  ``tests/unit/indexer/test_sqs.py`` (Task 14);
* that the registration flow writes the identity it was configured with —
  ``tests/unit/api/test_signup.py``.

Those are the ends. This module is the joins: that the two write paths draw the
same identity and the same width from one place, that the width they accept is
the width the column stores, and that the class object carrying "the stored
vectors are not comparable" is one object the whole way from the repository to
the consumer's classifier.
"""

from __future__ import annotations

import importlib.util
import inspect
import io
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any
from uuid import UUID

import numpy as np
import pytest
from starlette.datastructures import UploadFile

from api import signup
from api.exceptions import InvalidEmbeddingError as SignupInvalidEmbeddingError
from api.exceptions import SignupError
from api.signup import register_face
from config import Config, config
from database import models
from database.repositories import IncompatibleVectorError
from indexer import matching, pipeline, sqs
from indexer.inference import EMBEDDING_DIM, DetectedFace, InferenceEngine
from indexer.matching import match_faces
from indexer.pipeline import InvalidEmbeddingError as PipelineInvalidEmbeddingError

pytestmark = pytest.mark.unit

SERVICE_ROOT = Path(__file__).resolve().parents[2]
# The one real photograph in the repository, so the registration flow runs over
# bytes a client could actually send rather than a hand-built double.
SAMPLE_FACE = SERVICE_ROOT / "tests" / "data" / "sample_face.jpg"
# The revision a fresh database is built from, and the procedure this module's
# document pins.
MIGRATIONS = SERVICE_ROOT / "migrations" / "versions"
INITIAL_MIGRATION = MIGRATIONS / "001_initial.py"
UPGRADE_DOCUMENT = SERVICE_ROOT / "docs" / "model-upgrade.md"

_USER_ID = UUID("8d3f0d0e-4f6e-4a1e-9d3e-2a52f1c9d4b7")


# ── Doubles ───────────────────────────────────────────────────────────────────


class StubEngine(InferenceEngine):
    """A real engine minus the model: ``detect`` answers with what the test set.

    Constructed the way the app constructs one, with no ``embedding_dim`` of its
    own, so the width this double hands to the flow is the width the process's
    engine produces.
    """

    def __init__(self) -> None:
        super().__init__()
        self.faces: list[DetectedFace] = []

    def detect(self, image: np.ndarray) -> list[DetectedFace]:
        return list(self.faces)


@dataclass(frozen=True)
class RecordedWrite:
    """One call to ``upsert_embedding``, exactly as the registration made it."""

    session: Any
    user_id: UUID
    embedding: Any = field(repr=False, compare=False)
    model_name: str
    model_version: str
    preprocessing_version: str


@dataclass(frozen=True)
class RecordedQuery:
    """One call to ``nearest_users``, exactly as the event path made it."""

    session: Any
    embedding: Any = field(repr=False, compare=False)
    model_name: str
    model_version: str
    preprocessing_version: str
    k: int
    max_distance: float


class RecordingIndex:
    """Both ends of the identity, recorded where each layer decides it.

    ``upsert_embedding`` is the write a registration makes; ``nearest_users`` is
    the query the event path makes. A test that compares what each was told fails
    on a literal in either place, which is the drift this module exists for.
    """

    def __init__(self) -> None:
        self.writes: list[RecordedWrite] = []
        self.queries: list[RecordedQuery] = []

    async def upsert_embedding(
        self,
        session: Any,
        user_id: UUID,
        embedding: Any,
        *,
        model_name: str,
        model_version: str,
        preprocessing_version: str,
    ) -> None:
        self.writes.append(
            RecordedWrite(
                session=session,
                user_id=user_id,
                embedding=embedding,
                model_name=model_name,
                model_version=model_version,
                preprocessing_version=preprocessing_version,
            )
        )

    async def nearest_users(
        self,
        session: Any,
        embedding: Any,
        *,
        model_name: str,
        model_version: str,
        preprocessing_version: str,
        k: int,
        max_distance: float,
    ) -> list[tuple[UUID, float]]:
        self.queries.append(
            RecordedQuery(
                session=session,
                embedding=embedding,
                model_name=model_name,
                model_version=model_version,
                preprocessing_version=preprocessing_version,
                k=k,
                max_distance=max_distance,
            )
        )
        return []

    @property
    def stored_identity(self) -> tuple[str, str, str]:
        """The triple the registration wrote, or a failure if it wrote nothing."""
        assert len(self.writes) == 1, f"expected one registration write, saw {len(self.writes)}"
        write = self.writes[0]
        return (write.model_name, write.model_version, write.preprocessing_version)

    @property
    def queried_identity(self) -> tuple[str, str, str]:
        """The triple the event path asked the index with, or a failure if it never asked."""
        assert len(self.queries) == 1, f"expected one query, saw {len(self.queries)}"
        query = self.queries[0]
        return (query.model_name, query.model_version, query.preprocessing_version)


# ── Fixtures ──────────────────────────────────────────────────────────────────


@pytest.fixture
def index(monkeypatch: pytest.MonkeyPatch) -> RecordingIndex:
    """The embedding index at both of its call sites: the write and the query.

    Both modules imported the function into their own namespace, so both names
    are patched. The flow's own inputs stay the four it names — the upload, the
    user id, the engine and the settings — and no seam exists for a test.
    """
    recorder = RecordingIndex()
    monkeypatch.setattr(signup, "upsert_embedding", recorder.upsert_embedding)
    monkeypatch.setattr(matching, "nearest_users", recorder.nearest_users)
    return recorder


@pytest.fixture
def engine() -> StubEngine:
    return StubEngine()


def settings_for(updates: dict[str, Any]) -> Config:
    """The deployment's settings with this test's identity — and knobs — set on them.

    Built from the process ``config``, as the app's own settings are, so every
    other setting stays the one the service runs with.
    """
    return config.model_copy(update=updates)


def recorded_identity(settings: Config) -> tuple[str, str, str]:
    """The triple a row is recorded under, as ``settings`` states it.

    The preprocessing version is the derived one, not the raw setting: what a row
    carries is ``recorded_preprocessing_version``, and the base is only an input
    to it.
    """
    return (
        settings.face_model_name,
        settings.face_model_version,
        settings.recorded_preprocessing_version,
    )


def upload() -> UploadFile:
    """The sample photograph, shaped like the multipart upload a route hands over."""
    data = SAMPLE_FACE.read_bytes()
    return UploadFile(io.BytesIO(data), filename="face.jpg", size=len(data))


def face(*, seed: int = 0, dim: int = EMBEDDING_DIM) -> DetectedFace:
    """One detected face whose embedding no other seed reproduces."""
    vector = np.random.RandomState(seed).randn(dim)
    return DetectedFace(
        embedding=(vector / np.linalg.norm(vector)).astype(np.float32),
    )


# ── One identity, decided once ────────────────────────────────────────────────


@pytest.mark.parametrize(
    ("configured", "identity"),
    [
        pytest.param(
            {
                "face_model_name": "arcface_r100",
                "face_model_version": "3.1",
                "face_preprocessing_version": "2.0",
            },
            ("arcface_r100", "3.1", "2.0+det=hog+jit=1"),
            id="another-model",
        ),
        pytest.param(
            {
                "face_model_name": "dlib_face_recognition_resnet_model_v1",
                "face_model_version": "2.0",
                "face_preprocessing_version": "1.1",
                "face_detection_model": "cnn",
                "num_jitters": 4,
            },
            ("dlib_face_recognition_resnet_model_v1", "2.0", "1.1+det=cnn+jit=4"),
            id="bumped-version-and-knobs",
        ),
    ],
)
async def test_registration_and_the_event_path_read_one_identity(
    configured: dict[str, Any],
    identity: tuple[str, str, str],
    index: RecordingIndex,
    engine: StubEngine,
) -> None:
    """The triple written at registration is the triple the event path queries with.

    Both sides are run for real — the registration flow over the sample photo,
    and the matching stage with the repository stubbed — against one settings
    object, and the recorded write and the recorded query must be the same three
    strings that object states. The values are this test's, not the process
    config's, so a literal in either place fails rather than agreeing by luck
    with the defaults; the precondition below says so out loud.

    The record carries the **derived** preprocessing version, and the second
    parameter set moves both encoding knobs, so a site that composed its own
    string — or composed only part of it — is a different string here rather than
    a silent second derivation site.

    The returned :class:`~api.signup.RegistrationResult` is compared too: it is
    what the client is told was stored, and an operator deciding whether a user
    must register again reads it.
    """
    settings = settings_for(configured)
    engine.faces = [face(seed=1)]
    session = object()

    assert recorded_identity(settings) == identity
    assert identity != recorded_identity(config)

    registration = await register_face(
        upload(), user_id=_USER_ID, engine=engine, session=session, settings=settings
    )
    await match_faces(session, [face(seed=2)], settings=settings)

    assert index.stored_identity == identity
    assert index.queried_identity == identity
    assert (
        registration.model_name,
        registration.model_version,
        registration.preprocessing_version,
    ) == identity


def test_the_recorded_preprocessing_version_composes_the_base_with_the_knobs() -> None:
    """The string a row records is the base *plus* the two settings that move the encoding.

    A replacement rather than a composition would throw away the operator's own
    expression of a change nothing else covers — the decode, the colour order and
    the encoding's alignment model have no setting behind them — so the configured
    base survives in front of the two knobs, and the knobs are named in the string
    so a row says which pipeline produced it.
    """
    settings = settings_for({"face_preprocessing_version": "2.0"})

    assert settings.recorded_preprocessing_version == "2.0+det=hog+jit=1"

    moved = settings_for(
        {
            "face_preprocessing_version": "2.0",
            "face_detection_model": "cnn",
            "num_jitters": 3,
        }
    )

    assert moved.recorded_preprocessing_version == "2.0+det=cnn+jit=3"


def test_the_upgrade_document_states_the_identity_change_this_release_makes() -> None:
    """The one sentence an operator has to act on for this release is written down.

    Deriving the recorded preprocessing version moves every existing row's
    identity from ``1.0`` to ``1.0+det=hog+jit=1``, so landing this release is
    itself an identity change even though no vector moved: matching finds no row
    of the deployed identity, the first jobs holding a face fail permanently with
    ``incompatible_vector``, and every user has to register again. That is a
    deployment procedure, not a footnote — and nothing bound it, so the whole
    section could have been deleted with every test still green, leaving the
    operator to discover it from a failing queue.

    The two values are not typed into the assertion: the base and the derived
    string are read from settings built with the shipped defaults, which is where
    the document says they come from. Asserting the section's heading as well as
    the sentence is what makes deleting it a failure rather than a smaller match.
    """
    document = (SERVICE_ROOT / "docs" / "model-upgrade.md").read_text(encoding="utf-8")
    shipped = Config(
        _env_file=None,
        jwks_url="http://auth/.well-known/jwks.json",
        match_max_distance=0.6,
        match_neighbours=5,
        s3_allowed_buckets=["smartdrive-photos"],
        sqs_job_queue_url="http://sqs/jobs",
        sqs_results_queue_url="http://sqs/results",
    )

    assert "### One-time note" in document
    assert (
        f'from `"{shipped.face_preprocessing_version}"` '
        f'to `"{shipped.recorded_preprocessing_version}"`'
    ) in document


@pytest.mark.parametrize(
    ("before", "after"),
    [
        pytest.param({"num_jitters": 1}, {"num_jitters": 3}, id="jitter-count"),
        pytest.param(
            {"face_detection_model": "hog"}, {"face_detection_model": "cnn"}, id="detector"
        ),
    ],
)
async def test_a_knob_that_moves_the_encoding_moves_the_recorded_identity(
    before: dict[str, Any],
    after: dict[str, Any],
    index: RecordingIndex,
    engine: StubEngine,
) -> None:
    """Either knob is a different vector space, so it is a different identity on the row.

    The detector decides which pixels are cropped and the jitter count decides how
    the encoder averages its answer, and both move the embedding without touching
    the configured version. A registration made before either change and a query
    made after it would be compared as though one pipeline had produced both:
    distances that look ordinary and mean nothing, with nothing failing.

    The base is the test's own and does not move between the two registrations, so
    the difference asserted here can only come from the knob.
    """
    engine.faces = [face(seed=1)]
    session = object()

    for updates in (before, after):
        await register_face(
            upload(),
            user_id=_USER_ID,
            engine=engine,
            session=session,
            settings=settings_for({"face_preprocessing_version": "2.0", **updates}),
        )

    first, second = index.writes
    assert (first.model_name, first.model_version) == (second.model_name, second.model_version)
    assert first.preprocessing_version.startswith("2.0")
    assert second.preprocessing_version.startswith("2.0")
    assert first.preprocessing_version != second.preprocessing_version


# ── One width, decided once ───────────────────────────────────────────────────


def migration_dimension() -> int:
    """``EMBEDDING_DIM`` as the initial revision declares it.

    The revision is the DDL a fresh database is built from — ``alembic upgrade
    head`` against an empty schema runs this file and nothing else — so a width
    it states that the models and the code do not is a deployment where every
    registration fails at the column. Loaded by path because its module name
    starts with a digit and is not a valid identifier.
    """
    spec = importlib.util.spec_from_file_location("face_recognition_001_initial", INITIAL_MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return int(module.EMBEDDING_DIM)


def engine_dimension() -> int:
    """The width the process's face engine will produce.

    ``main.py`` constructs :class:`~indexer.inference.InferenceEngine` with a
    detection model and a jitter count and passes no ``embedding_dim``, so the
    parameter's default is the width this deployment's vectors have. There is no
    setting for it: a width change is a code change and a migration, never an
    environment variable.
    """
    default = inspect.signature(InferenceEngine.__init__).parameters["embedding_dim"].default
    return int(default)


def test_the_embedding_dimension_is_one_number_in_every_layer() -> None:
    """The engine, the validation and the column state one width, not three copies of it.

    Three separate numbers have to agree for a registration to be storable and a
    match to be comparable: the width the engine embeds at — which is also the
    width both write paths validate against — the width the column is declared
    with, and the default the process's face engine is built from. They are
    written in two files, and a model upgrade that changes the width is exactly
    the change that edits one and forgets the other — after which a vector of the
    engine's width reaches a column that cannot hold it and every registration
    fails at the database instead of at the flow.
    """
    column = models.UserFaceEmbedding.__table__.c.embedding

    assert models.EMBEDDING_DIM == EMBEDDING_DIM
    assert column.type.dim == EMBEDDING_DIM
    assert engine_dimension() == EMBEDDING_DIM


def test_the_revision_that_builds_the_column_states_the_same_width() -> None:
    """While ``001`` is the whole schema, the width a fresh database gets is its number.

    ``alembic upgrade head`` against an empty database runs that one file, so a
    width it states that the code does not is a deployment where the column is
    built at one size and every vector is written at another. The revision calls
    itself a frozen snapshot — "a different size is a new revision, not an edit
    to this one" — so the premise is asserted too: the day a second revision
    exists, the width a fresh database is built with stops being this file's
    statement and becomes the chain's, and that is a question for a real database
    (``tests/integration/test_migration.py``) rather than for this module.
    """
    revisions = sorted(MIGRATIONS.glob("[0-9]*.py"))

    assert len(revisions) == 1, (
        f"{len(revisions)} revisions exist, so 001 is no longer the whole schema: verify the "
        "chain's column width against a real database instead, and update "
        "docs/model-upgrade.md rather than editing the frozen revision"
    )
    assert migration_dimension() == EMBEDDING_DIM


async def test_the_width_the_flow_stores_is_the_width_the_engine_produces(
    index: RecordingIndex, engine: StubEngine
) -> None:
    """The engine's own vector width is what reaches the column, or nothing does.

    Two arms, and both are about where the boundary is decided. A vector of the
    width the engine produces is written with exactly the column's width — so the
    flow's check and the column agree in practice, not merely as two equal
    constants. A vector of a width the column cannot hold is refused by the flow
    with its own controlled failure and **no write is attempted**: the difference
    matters operationally, because a refusal from PostgreSQL arrives as
    ``persistence_failed`` — a 500 that sends an operator to the database — while
    a model whose width outgrew the column is a fact about the model.
    """
    settings = config
    engine.faces = [face(seed=1, dim=EMBEDDING_DIM)]
    session = object()

    await register_face(
        upload(), user_id=_USER_ID, engine=engine, session=session, settings=settings
    )

    assert np.asarray(index.writes[0].embedding).shape == (models.EMBEDDING_DIM,)

    engine.faces = [face(seed=2, dim=2 * models.EMBEDDING_DIM)]

    with pytest.raises(SignupInvalidEmbeddingError):
        await register_face(
            upload(), user_id=_USER_ID, engine=engine, session=session, settings=settings
        )

    assert len(index.writes) == 1


# ── One class object for one condition ────────────────────────────────────────


def test_the_compatibility_failure_is_one_class_the_consumer_recognises() -> None:
    """One class object carries "the stored vectors are incomparable", repository to classifier.

    The consumer classifies by the class object it caught, so the error the
    repository raises has to be the object the consumer imports. A lookalike
    defined or imported anywhere in between — a second ``IncompatibleVectorError``
    with its own home — would leave the consumer's explicit arm dead and the
    failure falling through to the unclassified default, which is transient: the
    message would be redelivered to fail identically until redrive carried it to
    the DLQ. The consumer imports the repository's own class, and the stage
    between them authors no failure type at all, so an instance can only travel
    as itself — which ``tests/unit/indexer/test_matching.py`` measures from the
    other side.
    """
    authored_by_matching = {
        name
        for name, member in vars(matching).items()
        if isinstance(member, type)
        and issubclass(member, BaseException)
        and member.__module__ == matching.__name__
    }

    assert sqs.IncompatibleVectorError is IncompatibleVectorError
    assert authored_by_matching == set()


def test_the_job_path_and_the_flow_keep_their_own_invalid_embedding() -> None:
    """Two layers, one code, two classes — and merging them would misfile the failure.

    ``invalid_embedding`` names the same condition on both write paths, and the
    two classes look like an obvious deduplication. They are not one: the
    consumer's taxonomy is keyed by the job path's class, and the API's class is
    not in it, so a job path raising the flow's failure would fall to the
    unclassified arm — transient — and a vector no retry can make storable would
    be redelivered until redrive gave up on it. The two families are disjoint on
    purpose, and the shared code is what makes the merge look safe.
    """
    assert PipelineInvalidEmbeddingError is not SignupInvalidEmbeddingError
    assert PipelineInvalidEmbeddingError.code == SignupInvalidEmbeddingError.code
    assert issubclass(PipelineInvalidEmbeddingError, pipeline.PipelineError)
    assert issubclass(SignupInvalidEmbeddingError, SignupError)
    assert not issubclass(SignupInvalidEmbeddingError, pipeline.PipelineError)
    assert not issubclass(PipelineInvalidEmbeddingError, SignupError)


# ── The procedure this all exists to make survivable ─────────────────────────


def test_the_upgrade_document_states_the_decisions_this_task_owns() -> None:
    """The procedure an operator follows is a deliverable, and it is in the tree.

    Three statements are the ones nothing else in the service can make for an
    operator: that the version a row records is derived rather than typed, that
    existing users must re-register because nothing here rebuilds a stored
    vector, and that a filtered HNSW scan can return fewer rows than ``k`` while
    the table holds two identities. Each sentence is asserted as it is written, so
    deleting a decision is what fails — rewording one is a change to this
    assertion, which is the point of it existing.
    """
    text = UPGRADE_DOCUMENT.read_text(encoding="utf-8")

    assert "derived from the base and the two knobs" in text
    assert "No automatic re-embedding pipeline is built here." in text
    assert "hnsw" in text.lower()
