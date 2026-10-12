import asyncio
import logging
from logging.config import fileConfig

from alembic import context
from sqlalchemy import pool
from sqlalchemy.engine import Connection
from sqlalchemy.ext.asyncio import create_async_engine

from config import config as app_config
from database.models import Base

# this is the Alembic Config object, which provides
# access to the values within the .ini file in use.
config = context.config

# Interpret the config file for Python logging.
# This line sets up loggers basically.
#
# Two things about ``fileConfig`` are wrong for a process that runs a migration
# in itself — the integration suites do, and an entrypoint that migrates before
# it serves would — and both are measured rather than assumed.
#
# Its ``disable_existing_loggers`` default is True, so an in-process upgrade
# disables every logger that already exists: measured immediately after
# ``upgrade head``, ``api.signup``, ``api.routes.health``, ``auth.jwks``,
# ``indexer.inference`` and ``s3.storage`` are all ``disabled``, and a
# ``logger.info`` from the signup flow produces no record at all. A log line
# that never happens cannot be grepped, and nothing about migrating says this
# process should stop logging.
#
# It also moves the root logger to alembic.ini's ``[logger_root]`` level
# (``WARN``), which would leave a hosting process quieter than it configured
# itself to be — a service started at ``LOG_LEVEL=INFO`` would keep only
# warnings from that point on. The level is restored around the call. A
# standalone ``alembic upgrade`` has Python's own default to restore, which is
# ``WARNING`` too, so the CLI's behaviour is unchanged; ``[logger_alembic]``'s
# own ``INFO`` level is set on alembic's logger either way, so migrations still
# report what they are doing.
if config.config_file_name is not None:
    root_level = logging.getLogger().level
    fileConfig(config.config_file_name, disable_existing_loggers=False)
    logging.getLogger().setLevel(root_level)

target_metadata = Base.metadata


def run_migrations_offline() -> None:
    url = app_config.postgres_dsn.unicode_string()
    context.configure(
        url=url,
        target_metadata=target_metadata,
        literal_binds=True,
        dialect_opts={"paramstyle": "named"},
    )

    with context.begin_transaction():
        context.run_migrations()


def do_run_migrations(connection: Connection) -> None:
    context.configure(connection=connection, target_metadata=target_metadata)

    with context.begin_transaction():
        context.run_migrations()


async def run_async_migrations() -> None:
    # The DSN comes from the service configuration, not from alembic.ini, so
    # migrations and the application can never disagree about the database.
    connectable = create_async_engine(
        app_config.postgres_dsn.unicode_string(),
        poolclass=pool.NullPool,
    )

    async with connectable.connect() as connection:
        await connection.run_sync(do_run_migrations)

    await connectable.dispose()


def run_migrations_online() -> None:
    asyncio.run(run_async_migrations())


if context.is_offline_mode():
    run_migrations_offline()
else:
    run_migrations_online()
