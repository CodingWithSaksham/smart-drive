import os
import pytest

os.environ["JWKS_URL"] = "http://test/jwks"
os.environ["JWKS_ISSUER"] = "http://test-issuer.com"

from fastapi.testclient import TestClient
from main import app
from unittest.mock import patch
from auth.exceptions import UnauthorizedException

client = TestClient(app)

def test_health_endpoint():
    response = client.get("/health")
    assert response.status_code == 200
    assert response.json() == {"status": "ok"}

def test_protected_route_missing_token():
    response = client.get("/protected")
    assert response.status_code == 401
    assert response.json()["detail"] == "Missing Authorization header"

def test_protected_route_invalid_scheme():
    response = client.get("/protected", headers={"Authorization": "Basic token"})
    assert response.status_code == 401
    assert response.json()["detail"] == "Invalid Authorization header"

@patch("auth.middleware.authorize_user")
def test_protected_route_valid_token(mock_authorize):
    mock_authorize.return_value = {"user_id": "test_user"}
    response = client.get("/protected", headers={"Authorization": "Bearer valid_token"})
    assert response.status_code == 200
    assert response.json()["message"] == "This is protected"

@patch("auth.middleware.authorize_user")
def test_protected_route_expired_token(mock_authorize):
    mock_authorize.side_effect = UnauthorizedException("Token has expired")
    response = client.get("/protected", headers={"Authorization": "Bearer expired_token"})
    assert response.status_code == 401
    assert response.json()["detail"] == "Token has expired"
