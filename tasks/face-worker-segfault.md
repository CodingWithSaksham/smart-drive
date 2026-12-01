# Face worker segfaults under concurrent inference

**Status:** open, not fixed. Seen 2026-11-29 on `fix/face-sqs-poll` (`960d1ed`).

## Symptom

The face worker died twice with exit code 139 (SIGSEGV) while processing a batch of 12 uploads.
It was not an out-of-memory kill (`OOMKilled=false`, about 5.7 GiB available).

| UTC | Event |
|---|---|
| 17:22:39 | worker ready |
| 17:23:21 | redelivered photos retrieved, no "Inference finished" seen afterwards |
| 17:23:37 | died, exit 139 |
| 17:23:41 | restarted, photos retrieved |
| 17:23:46 | died, exit 139 |

After recreating it with `WORKER_CONCURRENCY=1` **and** `SQS_MAX_MESSAGES=1`, all 12 jobs
completed with no restart.

## Environment

- Local Docker, `WORKER_CONCURRENCY` unset (default 4, `config.py`), `SQS_MAX_MESSAGES` default 10
- dlib 20.0.1, Python 3.11, HOG detector, 1 jitter
- Image: current source copied over a `face-recognition:latest` image built 2026-11-19, so
  installed dependencies may differ from the current `uv.lock`

## Likely cause (not proven)

- `indexer/sqs.py` runs up to `worker_concurrency` jobs at once and calls inference through
  `asyncio.to_thread`.
- All threads share one `InferenceEngine`, and `InferenceEngine.detect` takes no lock.
- The `face_recognition` library keeps `face_detector` and `face_encoder` as module-level dlib
  objects (`face_recognition/api.py`), so every thread uses the same ones.

Two settings were changed together and no stack trace was captured, so this is a hypothesis.

## Impact

- The CPU face tier in production sets `WORKER_CONCURRENCY=2`
  (`infra/terraform/templates/face.env.tftpl`). Whether 2 crashes is untested.
- A crash returns in-flight jobs to the queue. After 5 receives a job goes to the dead-letter
  queue, and the event-service reconciler does not sweep `queued` photos, so those stay queued.
- The API also calls `engine.detect` on threads (`api/signup.py`), so concurrent registrations
  may be exposed too. Untested.

## Reproduce

1. Start the stack as in the root README, leaving `WORKER_CONCURRENCY` unset. Set
   `PYTHONFAULTHANDLER=1` in `services/face-recognition/.env` to get a Python traceback.
2. Rebuild the image from the current lock file.
3. Register a face and upload a dozen or more photos.
4. `docker inspect <worker> --format '{{.RestartCount}} {{.State.ExitCode}}'` and
   `docker logs <worker>`.

Then change one setting at a time (concurrency 1 with 10 messages, then 2) to isolate it.

## Fix options

1. A `threading.Lock` around the dlib calls in `InferenceEngine.detect`. Smallest change and
   covers both the worker and the API; inference becomes serial per process.
2. Set concurrency to 1 in `face.env.tftpl` and the defaults. Workaround for the worker only.
3. Run inference in a process pool, if one core per instance is not enough.

Whichever is chosen, add a test that calls `detect` from several threads against the real model.
