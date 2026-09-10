.PHONY: up down proto test scale-indexer logs clean

test:
	REDIS_URL=redis://localhost:6379/0 \
	uv run pytest

test-unit:
	uv run pytest -k "not asyncio"

health:
	@curl -s http://localhost:8000/health | python3 -m json.tool

# ── Dev: quick smoke test ─────────────────────────────────────────────────────

smoke:
	@echo "=== Registering test face ==="
	@curl -s -X POST http://localhost:8000/faces/register \
		-F "user_id=test_user_001" \
		-F "photo=@tests/fixtures/face.jpg" | python3 -m json.tool
	@echo ""
	@echo "=== Submitting test images for indexing ==="
	@curl -s -X POST http://localhost:8000/events/evt_test_001/index \
		-H "Content-Type: application/json" \
		-d '{"images":[{"image_id":"img_1","image_url":"https://picsum.photos/800/600"}]}' \
		| python3 -m json.tool
	@echo ""
	@echo "=== Checking index status ==="
	@sleep 3
	@curl -s http://localhost:8000/events/evt_test_001/status | python3 -m json.tool


coverage:
	xdg-open htmlcov/index.html 2>/dev/null || open htmlcov/index.html
