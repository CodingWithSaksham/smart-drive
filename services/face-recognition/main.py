from fastapi import FastAPI, Depends
from auth.middleware import AuthMiddleware

app = FastAPI(
    title="Face Recognition Service",
    description="Microservice for extracting and indexing face embeddings",
    version="0.1.0",
)

# Add AuthMiddleware
app.add_middleware(AuthMiddleware)

@app.get("/health")
async def health():
    return {"status": "ok"}

@app.get("/protected")
async def protected():
    return {"message": "This is protected"}
