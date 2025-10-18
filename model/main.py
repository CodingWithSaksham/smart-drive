from fastapi import FastAPI

DEBUG = True

app = FastAPI(
    debug=DEBUG,
    docs_url=None,
    redoc_url=None,
    openapi_url=None,
)

if __name__ == "__main__":
    import uvicorn

    uvicorn.run("main:app", port=5000, reload=DEBUG)
