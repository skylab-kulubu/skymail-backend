# Üçüncü taraf bildirimleri

Bu depodaki bazı dosyalar [skylab-kulubu/skynotify-backend](https://github.com/skylab-kulubu/skynotify-backend) deposunun `de5251439eeb2f0346735f8fa058c0c80e4eee57` commit'inden (hesap silme ucu ve token doğrulayıcısı `dffbfcf87ea996de32e4b08a9e26e61c916f272d` commit'inden) kopyalanmış ya da uyarlanmıştır. Her birinin başında kaynağı ve telif satırı yazar. O dosyalar aşağıdaki MIT lisansı altındadır:

```text
MIT License

Copyright (c) 2026 Enes Genç

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

## Dosyalar

| Bu depoda | Kaynakta | |
|---|---|---|
| `internal/msauth/msauth.go` | `internal/msauth/msauth.go` | kopya |
| `internal/msauth/msauth_test.go` | `internal/msauth/msauth_test.go` | kopya |
| `internal/health/readiness.go` | `internal/health/readiness.go` | kopya |
| `internal/health/readiness_test.go` | `internal/health/readiness_test.go` | kopya |
| `internal/apperrors/apperror.go` | `internal/apperrors/apperror.go` | kopya |
| `internal/apperrors/errors.go` | `internal/apperrors/errors.go` | kopya |
| `internal/apperrors/problem.go` | `internal/apperrors/problem.go` | kopya |
| `internal/testpostgres/postgres.go` | `internal/testpostgres/postgres.go` | kopya |
| `internal/testpostgres/postgres_test.go` | `internal/testpostgres/postgres_test.go` | kopya |
| `internal/testpostgres/shared.go` | `internal/testpostgres/shared.go` | kopya |
| `internal/testpostgres/shared_test.go` | `internal/testpostgres/shared_test.go` | uyarlama |
| `internal/testpostgres/volume_test.go` | `internal/testpostgres/volume_test.go` | kopya |
| `internal/middlewares/internal_route_guard.go` | `internal/middlewares/internal_route_guard.go` | kopya |
| `db/migrations/embed.go` | `db/migrations/embed.go` | kopya |
| `internal/migrations/runner.go` | `internal/migrations/runner.go` | uyarlama |
| `internal/migrations/config.go` | `internal/migrations/config.go` | uyarlama |
| `internal/middlewares/auth.go` | `internal/middlewares/auth.go` | uyarlama |
| `internal/oidc/keyset.go` (`jsonWebKey.publicKey`) | `internal/erasuretoken/verifier.go` | uyarlama |
| `internal/config/config.go` | `internal/config/config.go` | uyarlama |
| `pkg/validator/validator.go` | `pkg/validator/validator.go` | uyarlama |
| `cmd/skymail-backend/serve.go` | `serve.go` | uyarlama |
| `cmd/skymail-backend/healthcheck.go` | `healthcheck.go` | uyarlama |
| `cmd/skymail-backend/routes.go` | `main.go` | uyarlama |
| `.github/workflows/checks.yml` | `.github/workflows/checks.yml` | uyarlama |
| `Dockerfile` | `Dockerfile` | uyarlama |
| `internal/graph/client.go` | `internal/bouncereader/graph.go` | uyarlama |
| `internal/reader/reader.go` | `internal/bouncereader/reader.go` | uyarlama |
| `internal/reader/config.go` | `internal/bouncereader/config.go` | uyarlama |
| `internal/reader/lock.go` | `internal/database/bounce_reader.go` | uyarlama |
| `internal/exchangeworker/config.go` (`decodeDER`) | `internal/msauth/msauth.go` | uyarlama |
| `cmd/skymail-exchange-worker/main.go` (`healthcheck`) | `healthcheck.go` | uyarlama |
