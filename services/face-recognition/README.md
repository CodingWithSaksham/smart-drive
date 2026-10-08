# SmartDrive CV Microservice

High-throughput face recognition pipeline for event photo filtering.
Built on Amazon SQS + gRPC + pgvector + face_recognition (dlib).

---

## Architecture

```
┌──────────────────────────────────────────────────────────────────────────┐
│  Go Backend (GoFiber)                                                    │
│                                                                          │
│  POST /profile/photo ──────────────────────────────────────────────────┐ │
│  POST /events/{id}/images ─────────────────────────────────────────┐   │ │
│  GET  /events/{id}/filter?user_id=...  ──────────────────────────┐ │   │ │
└──────────────────────────────────────────────────────────────────│─│───│─┘
                                                                   │ │   │
              ┌────────────────────────────────────────────────────│─│───┘
              │           CV Gateway (FastAPI :8000)                │ │
              │         REST ↔ Kafka bridge for ops calls           │ │
              └────────────────────────────────────────────────────│─│──┐
                          │                          │              │ │  │
               Kafka publish                  Kafka publish         │ │  │
           sd.face.register              sd.image.index             │ │  │
                   │                              │                 │ │  │
    ┌──────────────▼──────────────┐   ┌───────────▼─────────────── │ │  │
    │  Embedding Service (:50051) │   │  Indexer (×N workers)       │ │  │
    │  gRPC: RegisterFace,        │   │                             │ │  │
    │         DeleteFace          │   │  Kafka consumer →           │ │  │
    │                             │   │  aiohttp fetch (×32 conc.) │ │  │
    │  ProcessPoolExecutor        │   │  ProcessPoolExecutor        │ │  │
    │  face_recognition/dlib      │   │  face_recognition + EXIF   │ │  │
    │                             │   │                             │ │  │
    │  Redis ← embedding write    │   │  FAISS index add (per evt) │ │  │
    └─────────────────────────────┘   │  Redis ← FAISS persist     │ │  │
                                      │  Redis ← img meta write    │ │  │
                                      │                             │ │  │
                                      │  Kafka publish →            │ │  │
                                      │  sd.image.indexed           │ │  │
                                      └─────────────────────────────┘ │  │
                                                                       │  │
    ┌──────────────────────────────────────────────────────────────────▼  │
    │  Query Service (:50052) — gRPC streaming                            │
    │                                                                      │
    │  FilterByPerson    → FAISS ANN search over event index              │
    │  FilterByTimestamp → EXIF metadata scan                             │
    │  FilterCombined    → both, intersected                              │
    │  EventIndexStatus  → progress tracking                              │
    │                                                                      │
    │  In-memory FAISS cache (LRU, 64 events)                            │
    │  Embeddings from Redis                                               │
    └──────────────────────────────────────────────────────────────────────┘

                    ┌──────────────┐   ┌──────────────┐
                    │    Redis     │   │    Kafka      │
                    │  embeddings  │   │  8 partitions │
                    │  FAISS blobs │   │  per topic    │
                    │  img meta    │   │               │
                    │  event status│   │               │
                    └──────────────┘   └──────────────┘
```

---

## Services

| Service             | Port               | Role                                           |
| ------------------- | ------------------ | ---------------------------------------------- |
| `gateway`           | 8000 (HTTP)        | REST interface for Go backend, Kafka publisher |
| `embedding-service` | 50051 (gRPC)       | User face registration                         |
| `indexer`           | — (Kafka consumer) | Batch image processing, scales horizontally    |
| `query-service`     | 50052 (gRPC)       | Filter queries, streaming results              |
| `redis`             | 6379               | Embeddings, FAISS, metadata                    |
| `kafka`             | 9092               | Message bus                                    |

---

## Kafka Topics

| Topic                | Publisher          | Consumer      | Purpose                       |
| -------------------- | ------------------ | ------------- | ----------------------------- |
| `sd.image.index`     | gateway            | indexer       | Image URLs to process         |
| `sd.image.indexed`   | indexer            | Go backend    | Completed image notifications |
| `sd.face.register`   | gateway, embedding | query-service | Face registration events      |
| `sd.image.index.dlq` | indexer            | alerting      | Failed processing DLQ         |

---

## Quick Start

```bash
# 1. Start infrastructure + services
docker compose up -d

# 2. (Dev) Also start Kafka UI
docker compose --profile dev up -d

# 3. Compile proto stubs
chmod +x scripts/compile_proto.sh
./scripts/compile_proto.sh

# 4. Scale indexers horizontally
docker compose up --scale indexer=4 -d

# Check health
curl http://localhost:8000/health
```

---

## Integration with Go Backend

### 1. Register a User's Face

```
POST http://cv-gateway:8000/faces/register
Content-Type: multipart/form-data

user_id: "user_abc123"
photo: <binary>
```

### 2. Submit Event Images for Indexing

```
POST http://cv-gateway:8000/events/{event_id}/index
Content-Type: application/json

{
  "images": [
    {"image_id": "img_1", "image_url": "https://cdn.../img_1.jpg"},
    {"image_id": "img_2", "image_url": "https://cdn.../img_2.jpg"}
  ]
}
```

### 3. Query via gRPC (from Go backend)

```go
// Connect to QueryService
conn, _ := grpc.Dial("query-service:50052", grpc.WithInsecure())
client := pb.NewQueryServiceClient(conn)

// Filter by person
stream, _ := client.FilterByPerson(ctx, &pb.FilterByPersonRequest{
    EventId:       "evt_hackathon_2024",
    UserId:        "user_abc123",
    MinConfidence: 0.45,
    Limit:         0, // unlimited
})

for {
    match, err := stream.Recv()
    if err == io.EOF { break }
    fmt.Println(match.ImageUrl, match.Confidence)
}

// Filter by timestamp (e.g., morning session only)
stream, _ := client.FilterByTimestamp(ctx, &pb.FilterByTimestampRequest{
    EventId: "evt_hackathon_2024",
    StartTs: 1700000000000, // unix ms
    EndTs:   1700036000000,
})

// Both at once
stream, _ := client.FilterCombined(ctx, &pb.FilterCombinedRequest{
    EventId:       "evt_hackathon_2024",
    UserId:        "user_abc123",
    StartTs:       1700000000000,
    EndTs:         1700036000000,
    MinConfidence: 0.45,
})
```

---

## Performance Tuning

### Scale Indexer Workers

```bash
# More Kafka partitions = more indexer pods in parallel
docker compose up --scale indexer=8 -d
```

### Switch to InsightFace (Higher Accuracy)

```bash
# In docker-compose.yml or .env:
FACE_MODEL=insightface

# In requirements.txt, uncomment:
# insightface==0.7.3
# onnxruntime-gpu==1.18.0
```

### Enable CNN Detection (Slower but More Accurate)

```bash
USE_CNN_DETECTION=1
NUM_JITTERS=2  # more jitters = more stable embeddings, 2–3× slower
```

### GPU Acceleration

```yaml
# In docker-compose.yml, add to indexer and query-service:
deploy:
  resources:
    reservations:
      devices:
        - driver: nvidia
          count: 1
          capabilities: [gpu]
```

---

## EXIF Timestamp Flow

When an image is indexed:

1. `shared/exif.py` reads EXIF metadata from raw image bytes
2. Tries `Pillow → piexif → raw JPEG scan` (graceful fallback)
3. `DateTimeOriginal` field parsed → unix milliseconds
4. Stored in FAISS index entry + Redis image metadata
5. `FilterByTimestamp` scans these stored timestamps — no re-reading images

If no EXIF data: `taken_at = 0`, image excluded from timestamp filters but still face-searchable.

---

## Confidence Thresholds

| Threshold   | Meaning                                      |
| ----------- | -------------------------------------------- |
| `< 0.40`    | Very low — high false positive risk          |
| `0.40–0.50` | Default — balanced precision/recall          |
| `0.50–0.65` | High — strict matching                       |
| `> 0.65`    | Very strict — may miss partial faces, angles |

Tune via `FACE_TOLERANCE` env var or per-request `min_confidence` parameter.

---

## Directory Structure

```
cv-service/
├── proto/
│   └── face.proto              # Protobuf definitions
├── shared/
│   ├── config.py               # Central config (env vars)
│   ├── face_model.py           # Model abstraction (face_recognition / InsightFace)
│   ├── faiss_index.py          # Per-event FAISS index + registry
│   ├── store.py                # Redis stores (embeddings, status, metadata)
│   └── exif.py                 # EXIF timestamp extraction
├── embedding/
│   └── server.py               # gRPC EmbeddingService
├── indexer/
│   └── consumer.py             # Kafka consumer + batch processor
├── query/
│   └── server.py               # gRPC QueryService (streaming)
├── gateway/
│   └── main.py                 # FastAPI REST gateway
├── scripts/
│   ├── compile_proto.sh        # Generate gRPC stubs from face.proto
│   └── init.sql                # PostgreSQL schema
├── Dockerfile
├── docker-compose.yml
└── requirements.txt
```
