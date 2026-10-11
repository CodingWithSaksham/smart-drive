"""Session-wide test environment.

``config.Config()`` is constructed while ``config`` is imported and validates
every required setting, so these variables must exist before the first test
module imports the service. They are written here, once, instead of being
mutated per test module — a module that set only some of them failed at
collection time and took the whole session with it.

Values match the services in ``docker-compose.test.yml`` and the ones
``tests/test_storage.py`` asserts on. They overwrite whatever the ambient shell
has, so a test run does not depend on the developer's environment.
"""

import os

_TEST_ENV = {
    # PostgreSQL (psycopg 3 drives the async engine; the database lives in
    # docker-compose.test.yml).
    "POSTGRES_DSN": "postgresql+psycopg://smartdrive:smartdrive@localhost:5432/smartdrive",
    # Face matching has no defaults: the tests decide the tolerance explicitly.
    "MATCH_MAX_DISTANCE": "0.6",
    "MATCH_NEIGHBOURS": "5",
    # SQS
    "SQS_JOB_QUEUE_URL": "http://localhost:4566/000000000000/job-queue",
    "SQS_RESULTS_QUEUE_URL": "http://localhost:4566/000000000000/results-queue",
    "SQS_ENDPOINT_URL": "http://localhost:4566",
    # Object storage. Endpoint, region and credentials are Backblaze B2 shaped
    # so the storage tests exercise the production client configuration.
    "B2_ENDPOINT_URL": "https://s3.us-west-004.backblazeb2.com",
    "B2_REGION": "us-west-004",
    "B2_BUCKET": "my-bucket",
    "B2_ACCESS_KEY_ID": "test-key-id",
    "B2_SECRET_ACCESS_KEY": "test-application-key",
    "S3_ALLOWED_BUCKETS": '["my-bucket"]',
    # Auth. AUTH_ENABLED is pinned to the value the service ships with: it is a
    # dev bypass a developer may well have exported while running the service,
    # and every token test asserts on a verifier that is switched on.
    "JWKS_URL": "http://test/jwks",
    "AUTH_ENABLED": "true",
}

os.environ.update(_TEST_ENV)
