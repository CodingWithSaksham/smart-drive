from __future__ import annotations

import os

import pytest


class TestConfigDefaults:
    """Verify default values when no env vars are set."""

    def _fresh_config(self, env_overrides=None):
        """Import a fresh Config class with specific env vars."""
        import importlib

        env = {k: v for k, v in os.environ.items()}
        if env_overrides:
            env.update(env_overrides)
        # Clear relevant vars first
        for key in (env_overrides or {}).keys():
            os.environ.pop(key, None)
        # Re-evaluate using env_overrides context
        with pytest.MonkeyPatch().context() as m:
            for k, v in (env_overrides or {}).items():
                m.setenv(k, v)
            import shared.config as config_mod

            importlib.reload(config_mod)
            return config_mod.Config()

    def test_default_kafka_brokers(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.kafka_brokers == "kafka:9092"

    def test_default_kafka_group_id(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.kafka_group_id == "cv-indexer"

    def test_default_topic_image_index(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.topic_image_index == "sd.image.index"

    def test_default_topic_image_indexed(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.topic_image_indexed == "sd.image.indexed"

    def test_default_topic_face_register(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.topic_face_register == "sd.face.register"

    def test_default_topic_dlq(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.topic_index_dlq == "sd.image.index.dlq"

    def test_default_redis_url(self, monkeypatch):
        # Ambient REDIS_URL (compose and CI both set it) would mask the default,
        # which is the compose service name — not localhost.
        monkeypatch.delenv("REDIS_URL", raising=False)
        from shared.config import Config

        cfg = Config()
        assert cfg.redis_url == "redis://redis:6379/0"

    def test_default_redis_embedding_ttl_is_zero(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.redis_embedding_ttl == 0

    def test_default_redis_status_ttl(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.redis_status_ttl == 86_400 * 7

    def test_default_embedding_grpc_port(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.embedding_grpc_port == 50051

    def test_default_query_grpc_port(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.query_grpc_port == 50052

    def test_default_face_model(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.face_model == "face_recognition"

    def test_default_face_tolerance(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.face_tolerance == pytest.approx(0.45, abs=1e-6)

    def test_default_embedding_dim(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.embedding_dim == 128

    def test_default_faiss_index_type(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.faiss_index_type == "flat"

    def test_default_faiss_nlist(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.faiss_nlist == 100

    def test_default_batch_size(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.batch_size == 16

    def test_default_max_image_size_mb(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.max_image_size_mb == 20

    def test_default_gateway_host(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.gateway_host == "0.0.0.0"

    def test_default_gateway_port(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.gateway_port == 8000

    def test_default_log_level(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.log_level == "INFO"

    def test_default_otel_endpoint_empty(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.otel_endpoint == ""

    @pytest.mark.unit
    def test_default_jwks_cache_ttl(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.jwks_cache_ttl == 300

    @pytest.mark.unit
    def test_default_auth_enabled(self):
        from shared.config import Config

        cfg = Config()
        assert cfg.auth_enabled is True


class TestConfigFromEnv:
    """
    Verify env var overrides are picked up.

    Config is a frozen dataclass whose field defaults call os.getenv() at
    CLASS DEFINITION TIME (when the module is first imported).  To test env
    overrides we must reload the module after setting the variable, then
    restore the original module so later tests are unaffected.
    """

    def _config_with_env(self, monkeypatch, key, value):
        """Set env var, reload shared.config, return a fresh Config instance."""
        import importlib

        monkeypatch.setenv(key, value)
        import shared.config as config_mod

        importlib.reload(config_mod)
        return config_mod.Config()

    def test_kafka_brokers_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "KAFKA_BROKERS", "localhost:29092")
        assert cfg.kafka_brokers == "localhost:29092"

    def test_redis_url_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "REDIS_URL", "redis://myhost:6380/1")
        assert cfg.redis_url == "redis://myhost:6380/1"

    def test_face_model_insightface_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "FACE_MODEL", "insightface")
        assert cfg.face_model == "insightface"

    def test_face_tolerance_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "FACE_TOLERANCE", "0.6")
        assert cfg.face_tolerance == pytest.approx(0.6, abs=1e-6)

    def test_batch_size_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "BATCH_SIZE", "32")
        assert cfg.batch_size == 32

    def test_gateway_port_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "GATEWAY_PORT", "9090")
        assert cfg.gateway_port == 9090

    def test_log_level_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "LOG_LEVEL", "DEBUG")
        assert cfg.log_level == "DEBUG"

    def test_worker_processes_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "WORKER_PROCESSES", "8")
        assert cfg.worker_processes == 8

    def test_embedding_grpc_port_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "EMBEDDING_GRPC_PORT", "50061")
        assert cfg.embedding_grpc_port == 50061

    def test_query_grpc_port_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "QUERY_GRPC_PORT", "50062")
        assert cfg.query_grpc_port == 50062

    @pytest.mark.unit
    def test_jwks_url_from_env(self, monkeypatch):
        cfg = self._config_with_env(
            monkeypatch, "JWKS_URL", "https://auth.example.com/.well-known/jwks.json"
        )
        assert cfg.jwks_url == "https://auth.example.com/.well-known/jwks.json"

    @pytest.mark.unit
    def test_jwks_cache_ttl_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "JWKS_CACHE_TTL", "60")
        assert cfg.jwks_cache_ttl == 60

    @pytest.mark.unit
    def test_auth_enabled_from_env(self, monkeypatch):
        cfg = self._config_with_env(monkeypatch, "AUTH_ENABLED", "false")
        assert cfg.auth_enabled is False


class TestConfigSingleton:
    def test_cfg_is_config_instance(self):
        from shared.config import Config, cfg

        assert isinstance(cfg, Config)

    def test_cfg_is_frozen(self):
        from pydantic import ValidationError

        from shared.config import cfg

        # A frozen pydantic model raises ValidationError, not the
        # AttributeError a frozen dataclass would.
        with pytest.raises(ValidationError):
            cfg.batch_size = 999  # type: ignore[misc]

    def test_cfg_singleton_consistent(self):
        from shared.config import cfg as cfg1
        from shared.config import cfg as cfg2

        assert cfg1 is cfg2
