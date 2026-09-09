---
name: gen-test
description: Use when writing a new unit or integration test in SmartDrive — Go services using testify mocks + fiber httptest, or the Python model service using pytest with conftest.py fixtures — or when adding coverage for a handler, service, repository, or module
---

# gen-test

## Go (auth/payment/anti-virus pattern)

- Unit tests live in `services/<svc>/tests/unit/`, integration (testcontainers Postgres/Redis) in `services/<svc>/tests/integration/`.
- The code under test depends on an interface from `internal/interfaces/` — mock the interface with testify, never hit the real DB/Redis/client in unit tests.
- Build the fiber app with the mock wired in, call it with `httptest`, assert the JSON response shape.
- Before writing a testcontainers test, check `tests/integration/` — the suite may already cover the behavior, and those tests are slow.

```go
type MockRepo struct{ mock.Mock }

func (m *MockRepo) FindByEmail(_ context.Context, email string) (*models.User, error) {
    args := m.Called(email)
    u, _ := args.Get(0).(*models.User)
    return u, args.Error(1)
}

func TestLogin(t *testing.T) {
    repo := new(MockRepo)
    repo.On("FindByEmail", "a@b.com").Return(&models.User{ID: id, PasswordHash: hash}, nil)
    // wire mock into handler, httptest request, assert 200 + token shape
}
```

## Python (model service pattern)

- Reuse fixtures from `services/model/tests/conftest.py` (`norm_vec_128`, `tiny_jpeg_bytes`, `tiny_png_bytes`, `empty_faiss_index`, `populated_faiss_index`) — never regenerate test images or vectors inline.
- Group tests in classes per unit (see `TestConfigDefaults` in `test_config.py`).
- Async tests get `@pytest.mark.asyncio` (see `test_query_server.py`).
- Config tests use `pytest.MonkeyPatch` + `importlib.reload` on the config module (see `test_config.py`).

## Quick Reference

| Language | Mock strategy | Location | Run |
|----------|---------------|----------|-----|
| Go unit | testify mock of interface | `services/<svc>/tests/unit/` | `cd services/<svc> && go test ./... -race` |
| Go DB | testcontainers postgres/redis | `services/<svc>/tests/integration/` | same command |
| Python | pytest + conftest fixtures | `services/model/tests/` | `cd services/model && pytest tests/ -n auto` |

## Common Mistakes

- Mocking concrete types instead of the interface → brittle tests that break on refactors.
- Python: defining a local fixture that duplicates one in `conftest.py`.
- Putting a slow DB test in `tests/unit/` — pre-commit runs unit tests only, keep integration tagged/placed so the fast path stays fast.
- Forgetting `-race` when running Go tests — the Makefile always passes it.
