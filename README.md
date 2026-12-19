<div align="center">
  <a href="https://yildizskylab.com">
    <img src="https://raw.githubusercontent.com/skylab-kulubu/skylab-assets/main/logos/skylab/skylab-colored.svg" alt="SKY LAB Logosu" width="120" />
  </a>

  <h1>SkyMail API</h1>

  <p>
    SKY LAB'ın Kulüp adresleri ve ortak <code>info@</code> kutusu için<br />
    posta okuma, gönderme ve adres yönetimi arka ucu.
  </p>

  <p>
    <a href="https://github.com/skylab-kulubu/skymail-backend/actions/workflows/checks.yml"><img src="https://img.shields.io/github/actions/workflow/status/skylab-kulubu/skymail-backend/checks.yml?branch=main&style=flat-square&label=checks" alt="Checks" /></a>
    <img src="https://img.shields.io/badge/Go-1.27-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.27" />
    <img src="https://img.shields.io/badge/Fiber-v3-00ACD7?style=flat-square" alt="Fiber v3" />
    <img src="https://img.shields.io/badge/PostgreSQL-17-4169E1?style=flat-square&logo=postgresql&logoColor=white" alt="PostgreSQL 17" />
    <img src="https://img.shields.io/badge/Microsoft%20Graph-v1.0-0078D4?style=flat-square&logo=microsoft&logoColor=white" alt="Microsoft Graph v1.0" />
    <img src="https://img.shields.io/badge/OpenAPI-3.1-6BA539?style=flat-square&logo=openapiinitiative&logoColor=white" alt="OpenAPI 3.1" />
    <a href="https://github.com/skylab-kulubu/skymail-backend/pkgs/container/skymail-backend"><img src="https://img.shields.io/badge/GHCR-skymail--backend-2496ED?style=flat-square&logo=docker&logoColor=white" alt="GHCR" /></a>
    <a href="LICENSE"><img src="https://img.shields.io/badge/Lisans-MIT-green?style=flat-square" alt="MIT" /></a>
  </p>
</div>

> SkyMail'in arka ucu: Member'ların Kulüp adresleri (`ad.soyad@yildizskylab.com`) ve ortak Kulüp kutusu `info@`. Ürün `mail.yildizskylab.com`'da (sandbox `sandbox-mail.`), ön yüzü [skymail-frontend](https://github.com/skylab-kulubu/skymail-frontend). Karar: [e-skylab ADR-0100](https://github.com/skylab-kulubu/e-skylab/blob/main/docs/adr/0100-skymail-gives-yk-members-a-club-address-as-an-alias-of-info-and-runs-as-its-own-product.md). Bütün platformun birlikte kurulumu: [e-skylab](https://github.com/skylab-kulubu/e-skylab).

## İçindekiler

1. [Hızlı başlangıç](#hızlı-başlangıç)
2. [Amaç](#amaç)
3. [Platformdaki yeri](#platformdaki-yeri)
4. [Teknoloji](#teknoloji)
5. [Mimari](#mimari)
6. [Ana kavramlar](#ana-kavramlar)
7. [API](#api)
8. [Olaylar](#olaylar)
9. [Ayrıntılı işleyiş](#ayrıntılı-işleyiş)
10. [Yerel geliştirme](#yerel-geliştirme)
11. [Test](#test)
12. [CI](#ci)
13. [Dağıtım](#dağıtım)
14. [Güvenlik ve kişisel veri ilkeleri](#güvenlik-ve-kişisel-veri-ilkeleri)
15. [Katkı](#katkı)
16. [Ayrıntılı belgeler](#ayrıntılı-belgeler)

## Hızlı başlangıç

Hazır imaj GHCR'de ve herkese açık (giriş gerekmez): `ghcr.io/skylab-kulubu/skymail-backend`, iki platformlu (linux/amd64, linux/arm64). Sürümler SemVer'dir; her yayın bir `vX.Y.Z` GitHub Release'idir ve değişiklik notu oradadır (ADR 0103).

| Etiket | Ne |
|---|---|
| `vX.Y.Z` | bir yayın; değişmez (main'de bir kez derlenen imaja eklenir, yeniden derlenmez). İlk yayından sonra görünür |
| `vX.Y`, `vX`, `latest` | o dizideki son yayın / son kararlı yayın. İlk `vX.Y.Z` yayınından önce `latest`, main'in ADR 0103 geçişinden önceki son imajında durur ve ilerlemez; o zamana dek `sandbox` ya da `sha-<7>` kullanılır |
| `sha-<7>` | tek bir commit'in imajı |
| `sandbox` | main'in son hali (her main push'unda); dış kurulum için değil |
| `production` | platformun production'ında koşan; dış kurulum için değil |

**Posta sunucusu:** SkyMail SMTP ya da IMAP sunucusu kullanmaz. Posta kutusu Microsoft 365'teki tek Exchange Online kutusu `info@`'dur ve yalnız Microsoft Graph (v1.0) ile okunur ve yazılır. Denemek için `SKYMAIL_GRAPH=fake`: süreç içinde bellek içi sahte bir `info@` kutusu açılır, Graph'ın HTTP dilini konuşur, dışarıya hiçbir posta gitmez ("Sahte Graph"). Gerçek kutu yalnız production'da: `SKYMAIL_GRAPH=graph` ve `GRAPH_*` sertifikası.

En kolayı repodaki örnek compose: [`examples/docker-compose.yml`](examples/docker-compose.yml) (PostgreSQL 17 + imaj, sahte Graph).

```bash
POSTGRES_PASSWORD=yalnizharfverakam docker compose -f examples/docker-compose.yml up -d
curl -i http://127.0.0.1:3000/readyz      # 204: hazır
# API belgesi: http://127.0.0.1:3000/docs
```

```yaml
services:
  postgres:
    image: postgres:17-alpine
    environment:
      POSTGRES_USER: skymail
      POSTGRES_PASSWORD: ${POSTGRES_PASSWORD:?POSTGRES_PASSWORD gerekli}
      POSTGRES_DB: skymail
    volumes:
      - skymail-db:/var/lib/postgresql/data
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U skymail -d skymail"]
      interval: 5s
      timeout: 3s
      retries: 20

  skymail-backend:
    image: ghcr.io/skylab-kulubu/skymail-backend:${SKYMAIL_TAG:-latest}
    depends_on:
      postgres:
        condition: service_healthy
    environment:
      DATABASE_URL: postgres://skymail:${POSTGRES_PASSWORD:?POSTGRES_PASSWORD gerekli}@postgres:5432/skymail?sslmode=disable
      DATABASE_MIGRATIONS_MODE: apply
      KEYCLOAK_REALM_URL: ${KEYCLOAK_REALM_URL:-https://keycloak.example/realms/<realm>}
      SKYMAIL_GRAPH: fake
      SKYMAIL_READER: "on"
    ports:
      - "127.0.0.1:3000:3000"
    stop_grace_period: 30s

volumes:
  skymail-db:
```

Kendi PostgreSQL'in varsa tek `docker run` yeter:

```bash
docker run --rm -p 127.0.0.1:3000:3000 \
  -e DATABASE_URL='postgres://user:pass@db.example.com:5432/skymail?sslmode=disable' \
  -e DATABASE_MIGRATIONS_MODE=apply \
  -e KEYCLOAK_REALM_URL=https://keycloak.example.com/realms/ornek \
  -e SKYMAIL_GRAPH=fake \
  ghcr.io/skylab-kulubu/skymail-backend:latest   # son yayın; belirli sürüm için :vX.Y.Z (ilk yayına dek: :sandbox)
```

**Zorunlu ortam değişkenleri** (gerisi isteğe bağlı; tam liste "Ortam değişkenleri"nde):

| Değişken | Anlamı | Örnek |
|---|---|---|
| `DATABASE_URL` | PostgreSQL bağlantısı (boş bir veritabanı yeter) | `postgres://user:pass@localhost:5432/skymail?sslmode=disable` |
| `DATABASE_MIGRATIONS_MODE` | İlk kurulumda `apply`: gömülü göçler port açılmadan uygulanır. Varsayılan `off` şemayı kurmaz | `apply` |
| `KEYCLOAK_REALM_URL` | `/v1` token'larını doğrulayan realm (issuer ve JWKS); token'ların `iss`'iyle aynı genel adres | `https://keycloak.example.com/realms/ornek` |
| `SKYMAIL_GRAPH` | `fake` (bellek içi kutu) ya da `graph` (gerçek `info@`, yalnız production). Varsayılanı yok | `fake` |

**Sağlık uçları:**

| Uç | Yanıt |
|---|---|
| `GET /healthz` | Canlılık: süreç cevap verdikçe 204 |
| `GET /readyz` | Hazırlık: görev kapanmıyor, `KEYCLOAK_REALM_URL` realm'in issuer'ı (realm cevap verdiyse) ve veritabanı cevap veriyorsa 204, değilse 503. İmajın `HEALTHCHECK`'i (`skymail-backend healthcheck`) bunu sorar; curl gerekmez |
| `GET /docs`, `GET /docs/openapi.json` | API belgesi (Scalar) ve OpenAPI 3.1 dosyası |
| `GET /v1/metrics` | Prometheus metni; yalnız kabın içinden (127.0.0.1 ya da ::1 dışından ve vekilden geçen istek 404) |

**İlk kullanım:**

1. Keycloak realm'inde `skymail` istemcisi olmalı: token'ın `aud`'u `skymail`'i adlandırmalı ve `azp`'si `skymail` olmalı (yoksa 401). Rolleri `skymail:use` ve `skymail:manage` (YK), `skymail:read` (DK), `skymail:addresses` (YK ve ADMIN: yalnız adresler). SKY LAB realm'inde bunları e-skylab-keycloak'ın uzlaştırıcısı kurar.
2. Rolsüz bir Member token'ıyla `GET /v1/me` çalışır; `GET /v1/me/address` adres atanana dek 404 `address.not_assigned` döner.
3. Kulüp adresi atamak (`POST /v1/addresses`, `skymail:manage` ya da `skymail:addresses`) sahibin Member olduğunu core'a sorar: `CORE_URL` ve servis hesabı (`KEYCLOAK_SERVICE_CLIENT_ID`/`_SECRET`, core'un `members:read`'i) yoksa 503 `address.membership_unavailable`. Yani tek başına imajla sağlık, belge ve `/v1/me` denenir; adres ve posta akışı core, Keycloak ve SkyNotify ile birlikte çalışır: tüm platform kurulumu [e-skylab](https://github.com/skylab-kulubu/e-skylab)'da.

## Amaç

SkyMail kulübün ortak posta ürünüdür. Bir Member'a verilen Kulüp adresi (`ad.soyad@yildizskylab.com`) ayrı bir kutu ya da lisans değil, tek Kulüp kutusu `info@`'nun Exchange takma adıdır. Bu servis o kutuyu Microsoft Graph ile okuyup dizine alır, her iletinin kimin görünümüne düştüğüne karar verir ("Benim postalarım", YK'nın ekip kutusu "info@ / Sahipsiz", DK'nın salt okur görünümü), kişinin kendi Kulüp adresinden ya da `info@` adına gönderimi yapar ve hangi adresin kimde olduğunu (atama, karantina, Exchange'e ekleme ve kaldırma planı, Keycloak'taki Kulüp e-postası) tutar. Hiçbir iletiyi silmez.

SkyNotify (bildirim ve toplu posta) ayrı bir üründür; bu servis onun içine girmez. 24 Kasım 2026'ya kadar "SkyMail" SkyNotify'ın adıydı (ADR-0091): eski ADR'lerde SkyMail ya da `skymail` SkyNotify demektir. Graph sertifika kodu (`internal/msauth`) skynotify-backend'den kopyadır; dosya başında kaynak commit yazar.

Bu sürümde:

- Sağlık uçları, metrik, API belgesi, Keycloak ile `/v1/me`.
- Adres eşlemesi: kim hangi Kulüp adresini kullanıyor; adres her Member'a verilir, "Benim postalarım"ı rol değil etkin adres açar (bilet 35).
- Saatlik üyelik denetimi, YK'dan çıkış sorusu, atama/bırakma bildirimi (SkyNotify).
- core'un üyelik olayları (RabbitMQ `skymail.core`, `EVENTS_ENABLED`): değişen kişide aynı kural hemen uygulanır.
- Kulüp e-postası eşitlemesi: etkin adres sahibinin Keycloak hesabına "Kulüp e-postası" (`clubEmail`) olarak yazılır, bırakılınca silinir; çıkış kutusu, işçi, gece uzlaştırması, bayrak (bilet 32).
- `info@`'yu dizine alan okuyucu: sınıflama, konuşma, kim neyi görür.
- "Benim postalarım"ın okuma uçları: liste, konuşma, ileti, ek, durumlar, arama; DK salt okur.
- Kişinin kendi Kulüp adresinden yeni posta: ekler, sınırlar, gönderim sonrası `from` denetimi. Yanıt, tümünü yanıtla ve ilet (bilet 16), taslak ve imza (bilet 17).
- Ekip kutusu "info@ / Sahipsiz" (bilet 18): okuma, ekip için tek durum, kişiye atama, `info@` adına gönderim ve yanıt, denetim kaydı. Ekip taslakları (`/v1/team/drafts`, bilet 41): bütün YK'nın, revizyon çakışması 409, DK salt okur.
- Yeni posta bildirimi (bilet 19) ve `info@`'nun boyut alarmı (bilet 20).
- Hesap silme (bilet 20): core'un silme komutu (`PUT /v1/account-erasures/{request_id}`, uygulama izni).

## Platformdaki yeri

SkyMail, [e-skylab](https://github.com/skylab-kulubu/e-skylab) platformunun bir ürünüdür ([mimari](https://github.com/skylab-kulubu/e-skylab/blob/main/docs/architecture.md), [repolar](https://github.com/skylab-kulubu/e-skylab/blob/main/docs/repositories.md)). Bu arka uç **dışarıya açık değil**: genel bir alan adı ya da Traefik yönlendirmesi yoktur. Onu yalnız iç ağdan, skymail-frontend'in sunucu tarafı (BFF, kişinin token'ıyla) ve core (hesap silme komutu, kendi servis hesabıyla) çağırır.

```mermaid
flowchart LR
  FE["skymail-frontend (BFF)<br/>mail.yildizskylab.com"] -->|"/v1, kişinin token'ı"| BE["skymail-backend"]
  CORE["core-backend"] -->|"PUT /v1/account-erasures"| BE
  BE -->|"JWKS, servis token'ı"| KC["Keycloak<br/>e-skylab realm"]
  BE -->|"sky-club-email: Kulüp e-postası"| KC
  BE -->|"POST /v1/members/resolve"| CORE
  BE -->|"POST /v1/notifications"| SN["skynotify-backend"]
  MQ[("RabbitMQ<br/>skymail.core")] -->|"core'un üyelik olayları"| BE
  BE -->|"Microsoft Graph v1.0"| EXO[("Kulüp kutusu info@<br/>Exchange Online")]
  BE --> PG[("PostgreSQL")]
```

| Karşı taraf | Yön | Ne için |
|---|---|---|
| skymail-frontend | gelen | Bütün `/v1` uçları; kişinin `skymail` istemcisine verilmiş token'ıyla |
| Keycloak | giden | Token doğrulaması için realm anahtarları (JWKS, önbellekte; istek başına çağrı yok); `skymail-service` servis hesabının token'ı; Kulüp e-postası için e-skylab-keycloak'ın `sky-club-email` ucu (`club-email:write`) |
| core-backend | giden | `POST /v1/members/resolve` (core'un `members:read`'i): atamada ve saatlik denetimde sahip Member mı, DK listesindeki adlar; `GET /v1/members` (Adres ver araması) ve `GET /v1/members/yk` (adresi olmayan YK) |
| core-backend | gelen | Hesap silme komutu `PUT /v1/account-erasures/{request_id}` (`core-erasure` servis hesabı, `skymail:account:erase`) |
| skynotify-backend | giden | `POST /v1/notifications` (`skynotify:notifications:send`): adres eklendi/kaldırıldı, yeni posta, ekip özeti, kutu boyutu |
| Microsoft Graph | giden | `info@`'nun okunması, gövde ve ekler, taslak ve gönderim, klasör boyutları; `skylab-skymail` uygulama kaydının sertifikasıyla |
| RabbitMQ | gelen | core'un üyelik olayları (`skymail.core`, `EVENTS_ENABLED`), yeniden deneme kopyaları `skymail.retry`'a |
| PostgreSQL | giden | Dizin, adresler, durumlar, taslak kayıtları, denetim kaydı, çıkış kutuları |

## Teknoloji

| Katman | Teknoloji |
|---|---|
| Dil | Go 1.27 (`go.mod`: `go 1.27.0`, `toolchain go1.27.5`; imaj `golang:1.27.5-alpine3.24` ile derlenir, `alpine` üstünde koşar) |
| HTTP | Fiber v3.5.0 (fasthttp 1.73.0) |
| Veritabanı | PostgreSQL 17 (yerel ve CI `postgres:17-alpine`), pgx v5.9.2 |
| Göçler | golang-migrate v4.19.1; SQL göçleri ikiliye gömülü |
| Posta | Microsoft Graph v1.0, Exchange Online `info@`; sertifikalı client credentials (Entra ID, `internal/msauth`); MIME yok |
| Kimlik | Keycloak: token yerelde doğrulanır (`internal/oidc`, JWKS önbelleği; hesap silme komutunda `internal/erasuretoken`), golang-jwt v5 |
| HTML | `golang.org/x/net/html` (gövde süzgeci), `golang.org/x/net/idna` (ana makine adları) |
| API belgesi | swag v2 (OpenAPI 3.1, `go tool swag`), Scalar arayüzü (`/docs`) |
| Ayar, günlük | viper 1.21, zerolog 1.35 (JSON satırları, [`skykit-go/obs/zerologobs`](https://github.com/skylab-kulubu/skykit-go)) |
| Gözlemlenebilirlik | [`skykit-go/obs`](https://github.com/skylab-kulubu/skykit-go): `X-Request-Id`, W3C `traceparent`, OpenTelemetry izi (OTLP/HTTP, uç yoksa kapalı), erişim satırı, RED histogramı |
| Olaylar | RabbitMQ (`amqp091-go`), CloudEvents 1.0, AsyncAPI 3.0; tüketici ortak modül [`skykit-go/events`](https://github.com/skylab-kulubu/skykit-go) (core'la aynı kod) |
| Metrik | Prometheus metin biçimi (`/v1/metrics`; `http_server_*`, `go_*`, `process_*` dahil) |
| Kapsayıcı | Docker (çok aşamalı), GHCR, Dokploy |

## Mimari

Tek ikili, tek süreç: HTTP sunucusu ve arka plan işleri (okuyucu, karantina süpürmesi, üyelik denetimi, core olaylarının tüketicisi, bildirim işçisi, Kulüp e-postası işçisi ve gece uzlaştırması, yeni posta işi, kutu boyutu) aynı süreçte goroutine olarak koşar. Birden çok görev koşabilir: dizine ya da dışarıya yazan işler danışma kilidiyle (PostgreSQL advisory lock) tek görevde koşar; ayrıntı her işin bölümünde.

```text
skymail-backend/
├── cmd/skymail-backend/   main.go (ayar, işler), routes.go (rotalar, gövde sınırları, hata işleyici),
│                          serve.go (kapanış), healthcheck.go (kapsayıcının sağlık komutu); uçtan uca testler
├── internal/
│   ├── config/            ortam değişkenleri (viper; çalışma dizininde .env varsa onun üstüne)
│   ├── middlewares/       token'dan kimlik, rol kapıları, /v1/metrics'in kab içi koruması
│   ├── handlers/          /v1 uçları
│   ├── apperrors/         application/problem+json hataları
│   ├── health/            /readyz, kapanışta trafikten çıkma
│   ├── addresses/         Kulüp adresi eşlemesi, durum geçişleri, karantina, hesap silmenin adres kısmı
│   ├── membership/        core'a üyelik sorusu, saatlik denetim
│   ├── core/              core istemcisi (skymail-service), adların kısa bellek önbelleği
│   ├── clubemail/         Kulüp e-postası eşitlemesi: istemci, işçi, gece uzlaştırması, metrik
│   ├── notices/           SkyNotify bildirim kuyruğu (address_notices) ve işçisi
│   ├── mailnotify/        yeni posta bildirimi: tercih, günlük özet, anlık, ekip özeti
│   ├── reader/            info@'yu dizine alan okuyucu ve sınıflama
│   ├── graph/             Microsoft Graph istemcisi; fakegraph/ bellek içi sahte info@
│   ├── msauth/            Entra ID sertifikalı token (skynotify-backend'den kopya)
│   ├── mail/              görünümler, durumlar, arama, atama
│   ├── mailhtml/          HTML gövde süzgeci (okuma ve gönderim)
│   ├── imageproxy/        uzak görsel vekili
│   ├── hosts/             ana makine adlarını DNS'in okuduğu biçimde karşılaştırma
│   ├── send/              gönderim, yanıt/ilet, taslaklar, kişi ve kutu sınırları
│   ├── signature/         kişi ve ekip imzası
│   ├── mailboxsize/       info@'nun boyutu, alarm, metrik
│   ├── erasure/           hesap silme komutunun işi
│   ├── erasuretoken/      hesap silme komutunun token denetimi (realm anahtarları)
│   ├── oidc/              /v1 token'ının yerel doğrulaması: JWKS önbelleği, issuer denetimi (skynotify-backend'le aynı)
│   ├── audit/             denetim kaydı (değişiklikle aynı işlemde)
│   ├── coreevents/        core'un üyelik olaylarının işleyicisi
│   ├── migrations/        gömülü göç koşucusu
│   ├── logging/           JSON günlük satırı (zerolog ve slog aynı alanlarla; Logf satırlarının köprüsü)
│   ├── outbound/          giden HTTP taşıyıcısı: traceparent; X-Request-Id yalnız platformun servislerine
│   └── testpostgres/      testler için geçici PostgreSQL konteyneri
├── pkg/validator/         yapı doğrulayıcı (go-playground/validator)
├── db/migrations/         YYYYMMDDHHMMSS_ad.up.sql / .down.sql, ikiliye gömülü
├── docs/                  OpenAPI 3.1 (swagger.json, swagger.yaml, docs.go): make docs üretir, elle değişmez
├── asyncapi.json          tüketilen olayların sözleşmesi; contracts/ core'un belgesinin kopyası ve sha256'sı
├── scripts/               asyncapi denetimi
├── examples/              docker-compose.yml: hazır imajla deneme
├── compose.dev.yml        yerel PostgreSQL (make db)
└── Dockerfile, Makefile, .env.example, THIRD_PARTY_NOTICES.md
```

**Katmanlar ve bağımlılık yönü:** `cmd` her şeyi kurar ve bağlar → `handlers` (HTTP: gövde, rol ve adres kapısı, yanıt) → alan paketleri (`addresses`, `mail`, `send`, `signature`, `mailnotify`, `erasure` …; kuralları ve PostgreSQL sorguları) → dış istemciler (`graph`, `core`, `clubemail`, `notices`, `msauth`). Alan paketleri HTTP bilmez; dış servise giden her yazma ya aynı işlemde bir çıkış kutusuna (`address_notices`, `club_email_sync`) yazılıp işçiyle gider ya da (Graph gönderimi) önce kaydı yazılır, sonra yapılır.

**Ana kalıplar:**

- **Çıkış kutusu (outbox):** SkyNotify bildirimleri ve Kulüp e-postası, adres geçişiyle aynı veritabanı işleminde yazılır; işçi 30 sn'de bir gönderir, büyüyen aralıkla yeniden dener.
- **Kuru koşu bayrakları:** riskli her iş `off` / `dry-run` / `on` ile açılır (`SKYMAIL_READER`, `SKYMAIL_MEMBERSHIP_CHECK`, `SKYMAIL_CLUB_EMAIL_SYNC`); `dry-run` sayar, hiçbir şeyi değiştirmez.
- **Toplu değişiklik freni:** üyelik denetimi ve gece uzlaştırması, uygulamadan önce değişiklikleri sayar; `max(5, %10)`'u aşarsa hiçbirini uygulamaz (Microsoft Entra Connect Sync "prevent accidental deletes").
- **Çift gönderim yok:** her gönderim `Idempotency-Key` ister; kayıt Graph'a gitmeden yazılır, sonuç belirsizse yeniden gönderilmez, okuyucu gönderilmiş kopyayı bulup kapatır.
- **Görünüm satırı:** iletiyi kimin gördüğü `access (message_id, view, via)` tablosundadır; satırı olmayan görünüm iletiyi hiçbir yerde görmez.
- **Sahte Graph:** sandbox, testler ve yerel geliştirme aynı `internal/graph` istemcisini bellek içi kutuya karşı koşar.

## Ana kavramlar

Terimler e-skylab [CONTEXT.md](https://github.com/skylab-kulubu/e-skylab/blob/main/CONTEXT.md)'dekiyle aynıdır.

| Terim | Anlamı |
|---|---|
| Member | `UYELER` ağacındaki kullanıcı. Kulüp adresi yalnız Member'a verilir; YK üyeliği koşul değil |
| YK, ADMIN, DK | YK bütün ekip kutusunu ve adresleri yönetir (`skymail:manage`); ADMIN yalnız adresleri yönetir, posta okumaz (`skymail:addresses`); DK her şeyi salt okur, hiçbir şey yazmaz (`skymail:read`, ADR-0077), her açışı denetim kaydına yazılır |
| Kulüp kutusu (Club mailbox) | Tek Exchange kutusu `info@yildizskylab.com`: bütün Kulüp adreslerinin ve `info@`'nun kendi postası. SkyMail hiçbir iletiyi silmez; "çöp" yalnız görünümden gizler |
| Kulüp adresi (Club address) | Kişinin `ad.soyad@yildizskylab.com` adresi: Kulüp kutusunun takma adı, ayrı kutu ya da hesap değil. Durumları `pending`, `active`, `released` (12 ay karantina), `available`, `removed`. Kişi başına en çok bir etkin adres |
| Kulüp e-postası (Club e-mail) | Etkin Kulüp adresinin kişinin Keycloak hesabındaki karşılığı (`clubEmail` özniteliği). Yalnız SkyMail yazar, yalnız adres etkinken durur; girişte kullanılır ama asla Primary e-posta olmaz ve ona hesap postası gitmez |
| Primary e-posta | Kişinin seçtiği okul ya da kişisel e-postası; SkyMail'in kişiye bildirimleri SkyNotify üzerinden buraya gider |
| Benim postalarım | Etkin Kulüp adresi olan herkesin, rolü olsun olmasın, kendi görünümü: o adrese gelen ve ondan giden posta |
| Ekip kutusu ("info@ / Sahipsiz", Team inbox) | YK'nın ortak görünümü: `info@`'ya gelen ve Sahipsiz iletiler. Okundu, yıldız, arşiv ve çöp bütün ekip için tektir; ileti bir ya da birkaç etkin Kulüp adresine atanabilir; yanıt varsayılan olarak `info@` adına gider |
| Sahipsiz ileti (Unowned message) | Etkin bir Kulüp adresine bağlanamayan ileti: Bcc ile gelen, bırakılmış adrese gelen ya da hiçbir kurala uymayan; ekip kutusuna ipucuyla düşer |
| Uygulama izni (Application permission) | Bir servisin servis hesabının doğrudan tuttuğu istemci rolü; uç kişi token'ını, rolü taşısa da reddeder (ADR-0101) |
| Hesap silme, Erasure command | core'un yönettiği hesap silmesinde SkyMail'e gelen komut (ADR-0051). Kişiyi anan satırlar Silinmiş kullanıcıya çevrilir, ileti silinmez |
| Silinmiş kullanıcı | Silinen kişinin yerine yazılan yer tutucu `sub` (`00000000-0000-4000-8000-000000000000`) |
| Bildirim (Notification) | SkyNotify'ın teslim ettiği ileti; SkyMail tür ve değişkenleri verir, şablon SkyNotify'ındır |

## API

Bütün iş uçları `/v1` altında. Uçların kaynağı koddaki açıklamalardan üretilen OpenAPI 3.1 belgesidir: çalışan serviste `GET /docs` (Scalar) ve `GET /docs/openapi.json`, repoda [`docs/swagger.yaml`](docs/swagger.yaml) ve [`docs/swagger.json`](docs/swagger.json). Platformun ortak API belge sayfası (Scalar, `api.yildizskylab.com` kökünde) hazırlanıyor; henüz canlı değil. Servis dışarıya açık olmadığı için bu uçları tarayıcıdan değil, skymail-frontend'in sunucusu ve core çağırır.

### Uçlar

| Uç | Ne yapar |
|---|---|
| `GET /healthz` | Canlılık: süreç cevap verdikçe 204. Başka hiçbir şeye sormaz. |
| `GET /readyz` | Hazırlık: görev kapanmıyor, `KEYCLOAK_REALM_URL` realm'in issuer'ı (realm cevap verdiyse) ve veritabanı cevap veriyorsa 204, değilse 503. Konteynerin sağlık denetimi (`skymail-backend healthcheck`) bunu sorar. |
| `GET /v1/metrics` | Prometheus metni (`skymail_up`, `skymail_ready`, okuyucunun `skymail_reader_*` sayaçları; isteklerin `http_server_request_duration_seconds{method,route,status_code}` ve `http_server_active_requests`'i; Go'nun `go_*` ve sürecin `process_*` aileleri). Yalnız kabın içinden (127.0.0.1 ya da ::1): başka bir adresten gelen bağlantı ve dış girişten gelen istek (`X-Forwarded-*`, `Forwarded`, `X-Real-IP` başlığı) 404 alır. |
| `PUT /v1/account-erasures/{request_id}` | core'un hesap silme komutu (Erasure command, ADR-0051; bilet 20). Uygulama izni (ADR 0101): yalnız `core-erasure` servis hesabının, `skymail` için verilmiş, `skymail:account:erase` rollü token'ı; kişinin token'ı 403. Ayrıntı: "Hesap silme". |
| `GET /v1/me` | Çağıran: Keycloak `sub`, ad ve SkyMail rolleri (rolsüz Member için `[]`). |
| `GET /v1/me/address` | Çağıranın `pending` ya da `active` adresi; yoksa 404 `address.not_assigned` ("Adresin henüz atanmadı."). Rol gerekmez. |
| `GET /v1/addresses?state=pending,active&in_yk=false&release_question=open` | Bütün adresler, adrese göre sıralı; sahibi için core'un son sözü (`in_yk`, `owner_erasing`, `owner_checked_at`) açık soru (`release_question`) ve etkin adresin hesaba yazılma durumu (`account_sync`: `synced`, `pending` "Hesaba yazılıyor", `failed` + `error_class`, ör. `address_taken` "Hesaba yazılamadı: adres başka bir hesapta"). Süzgeçler isteğe bağlı: durum, "YK'da değil" (`in_yk=false`), "Karar bekleyen" (`release_question=open`). `skymail:manage`, `skymail:addresses` ya da `skymail:read` (DK salt okur). |
| `POST /v1/addresses` | Adres ata: `{"address", "owner_sub"}`. Sahip Member olmalı (core'dan); değilse 422 `address.not_a_member`, core yanıt vermezse 503 `address.membership_unavailable`. `skymail:manage` ya da `skymail:addresses`. |
| `POST /v1/addresses/suggestions` | Ad ve soyaddan adres önerisi, her biri boş mu: `{"given_name", "family_name", "owner_sub"?}`. Adlar URL'de değil gövdede. `skymail:manage` ya da `skymail:addresses`. |
| `POST /v1/addresses/{address}/confirm-exchange` | `pending` → `active`: takma ad Exchange'te. `skymail:manage` ya da `skymail:addresses`. |
| `POST /v1/addresses/{address}/release` | `active` → `released` (12 ay karantina). `skymail:manage` ya da `skymail:addresses`. |
| `POST /v1/addresses/{address}/request-removal` | `released`/`available` adresin takma adının Exchange'ten kaldırılmasını iste. `skymail:manage` ya da `skymail:addresses`. |
| `POST /v1/addresses/{address}/confirm-removed` | Kaldırma istenmiş adres → `removed`. `skymail:manage` ya da `skymail:addresses`. |
| `POST /v1/addresses/{address}/release-question` | "X YK'dan çıktı, kulüp adresi bırakılsın mı?" sorusunun yanıtı: `{"answer": "release"\|"keep"}`. `skymail:manage` ya da `skymail:addresses` (DK görür, yanıtlayamaz). |
| `DELETE /v1/addresses/{address}` | `pending` atamayı geri al. Yeni adres silinir (karantina yok); `released`/`available`/`removed`'dan yeniden atanmış adres önceki hâline döner, karantina ve kaldırma isteği dahil. `skymail:manage` ya da `skymail:addresses`. |
| `POST /v1/addresses/{address}/exchange-retry` | Son komutu kalıcı hatayla düşen ya da süresi geçen adres için yeni Exchange komutu (`EXCHANGE_ALIAS_MODE=auto`). `skymail:manage` ya da `skymail:addresses`. Ayrıntı: "Exchange takma adları". |
| `GET /v1/exchange-commands/{id}` | Exchange işçisinin claim check'i: canlı komutun kaydı (adres, işlem, sürüm). Uygulama izni (ADR 0101): yalnız `skymail-exchange-worker` servis hesabının `skymail:exchange` rollü token'ı; kişinin token'ı 403. Ayrıntı: "Exchange takma adları". |
| `GET /v1/addresses/exchange-plan` | Takma ad sihirbazının girdisi: eklenecek (`pending`) ve kaldırılacak (kaldırması istenmiş) adresler, `generated_at` ile; `exchange_mode` (`manual` ya da `auto`) `EXCHANGE_ALIAS_MODE`'u söyler, ön yüz kipi buradan okur. `skymail:manage`, `skymail:addresses` ya da `skymail:read`. |
| `GET /v1/me/threads?view=…` | "Benim postalarım"daki konuşmalar, en yenisi önce, sayfalı. Görünüm `inbox` (varsayılan), `starred`, `sent`, `drafts` (boş: taslaklar `GET /v1/me/drafts`), `archive`, `junk`, `trash`; süzgeçler `unread`, `starred`, `has_attachments`, `from`, `to`, `after`, `before`, `page`, `page_size`. Etkin adres gerekir. |
| `GET /v1/me/threads/{id}` | Konuşmadaki, çağıranın gördüğü iletiler (gövdesiz), eskisi önce. |
| `GET /v1/me/messages/{id}` | İleti, gövdesi Graph'tan, sunucuda süzülmüş; ekleri ve uzak görselleri (vekil yolları). Açmak okundu yapmaz. |
| `GET /v1/me/messages/{id}/attachments/{aid}` | Ek, Graph'tan akışla, önbelleksiz; `inline=1` yalnız görselde (PDF indirilir). |
| `GET /v1/me/messages/{id}/remote-images/{n}` | Gövdedeki n'inci uzak görsel, SkyMail'in vekiliyle. |
| `POST /v1/me/messages/{id}/{action}` | `read`, `unread`, `star`, `unstar`, `archive`, `unarchive`, `trash`, `restore`: çağıranın kendi durumu. |
| `POST /v1/me/messages/batch` | Aynı değişiklik birden çok iletiye ya da konuşmaya (`message_ids`, `thread_ids`; en çok 500); hepsi ya da hiçbiri. |
| `POST /v1/me/trash/empty` | Çöpteki iletileri görünümden kalıcı gizler; `info@`'da kalırlar. |
| `GET /v1/me/search?q=…` | Tam metin arama (konu, gönderen, Kime/Bilgi, düz metin) + listenin süzgeçleri; konuşma döner. |
| `GET /v1/me/counts` | Görünüm başına okunmamış konuşma sayısı (rozetler). |
| `POST /v1/me/messages` | Yeni posta, çağıranın kendi etkin kulüp adresinden: `application/json` ya da `multipart/form-data` (`message` parçası + `attachments` dosyaları). `Idempotency-Key` başlığı zorunlu. 202 ve gönderim kaydı. |
| `POST /v1/me/messages/{id}/reply`, `…/reply-all`, `…/forward` | Görülen iletiye yanıt, tümüne yanıt, ilet; kişinin kendi adresinden, alıntıyla (bilet 16). |
| `GET /v1/me/messages/{id}/compose?mode=…` | Yanıtın/iletin varsayılanları: Kimden, Kime, Bilgi, konu, ilette taşınacak ekler. |
| `POST/GET /v1/me/drafts`, `GET/PATCH/DELETE /v1/me/drafts/{id}`, `POST /v1/me/drafts/{id}/attachments`, `DELETE …/attachments/{aid}`, `POST /v1/me/drafts/{id}/send` | Kişinin taslakları: yeni (ya da yanıt/ilet), otomatik kayıt, ekler, gönderim, silme (bilet 17). Yanıt/ilet taslağı yalnız kişinin metnini tutar; asıl ileti gönderimden hemen önce altına alıntılanır (`quote`: `none`, `reply`, `forward`; bilet 24). |
| `GET/PUT /v1/me/signature`, `GET/PUT /v1/team/signature` | Kişinin ve ekibin imzası, sınırlı HTML (bilet 17). |
| `GET/PUT /v1/me/notification-preference` | Yeni posta bildirimi tercihi: `daily` (varsayılan), `instant`, `off` (bilet 19). Etkin adresle, rolsüz. |
| `GET /v1/me/sends?state=…`, `GET /v1/me/sends/{id}` | Çağıranın gönderimleri: durum (`sending`, `sent`, `unknown`, `failed`, `confirmed`, `from_mismatch`), sayılar, bulunduysa gönderilmiş kopyanın ileti kimliği. İçerik yok. |
| `GET /v1/team/threads?view=…&source=…`, `…/threads/{id}`, `…/messages/{id}`, `…/messages/{id}/attachments/{aid}`, `…/messages/{id}/remote-images/{n}`, `/v1/team/search`, `/v1/team/counts` | "info@ / Sahipsiz": `open` (varsayılan), `assigned`, `starred`, `sent`, `drafts` (boş), `archive`, `junk`, `trash`; `source=info|unowned`; `hint` ve `assigned_to`. `skymail:manage`, ya da `skymail:read` (DK salt okur; açış denetim kaydına). |
| `POST /v1/team/messages/{id}/{action}`, `POST /v1/team/messages/batch`, `POST /v1/team/trash/empty` | Ekibin durumu (bütün YK için tek): `read`, `unread`, `star`, `unstar`, `archive`, `unarchive`, `trash`, `restore`. Çöp denetim kaydına. `skymail:manage`. |
| `POST /v1/team/messages/{id}/assign`, `…/unassign` | İletiyi etkin kulüp adreslerine ver / geri al: `{"addresses": [...]}`. `skymail:manage`. |
| `POST /v1/team/reassign`, `POST /v1/team/reassign/{id}/revoke` | Ayrılanın postalarını halefe: `{"from_sub", "to_sub"}`; geri alma yalnız o atamanın getirdiğini kaldırır. `skymail:manage` ya da `skymail:addresses` (yalnız `skymail:addresses` ile, yani ADMIN, halef çağıranın kendisi olamaz: 403 `mail.reassign_to_self`); liste `GET /v1/team/reassignments` ayrıca `skymail:read`. |
| `POST /v1/team/messages`, `POST /v1/team/messages/{id}/reply`, `…/reply-all`, `…/forward`, `GET /v1/team/messages/{id}/compose?mode=…` | Ekip kutusundan gönderim: `from` varsayılan `info@`, ya da çağıranın kendi etkin adresi. `skymail:manage`. |
| `GET /v1/team/sends`, `GET /v1/team/sends/{id}` | Çağıranın kendi gönderimleri (adresi olmayan YK üyesi için). `skymail:manage`. |
| `POST/GET /v1/team/drafts`, `GET/PATCH/DELETE /v1/team/drafts/{id}`, `POST /v1/team/drafts/{id}/attachments`, `DELETE …/attachments/{aid}`, `POST /v1/team/drafts/{id}/send` | Ekip taslakları (bilet 41): bütün YK görür, kaydeder, gönderir, siler; kayıtta ve gönderimde `revision` zorunlu (eski revizyon 409), `updated_by` son düzenleyen. `skymail:manage`; `GET`'ler `skymail:read` (DK: Bcc boş, liste ve açış denetim kaydına). |
| `GET /v1/people` | DK: etkin adresi olan herkes; `include=former` ile ardından adresi olmuş ama şimdi etkin adresi olmayanlar (`former: true`, son adresi ve `active_until`; silinen hesaplar hiç). `skymail:read`. |
| `GET /v1/people/{sub}/threads`, `…/threads/{id}`, `…/messages/{id}`, `…/messages/{id}/attachments/{aid}`, `…/messages/{id}/remote-images/{n}`, `…/search` | DK: bir kişinin "Benim postalarım"ı, salt okur; açış denetim kaydına. `skymail:read`. |
| `GET /v1/audit/mail-access?page=&page_size=` | DK'nın başkasının postasını okuması (SPEC §4: kim, ne zaman, hangi ileti): denetim kaydının yalnız DK okuma satırları, en yeni önce; `box` (`person` + `person_sub` ya da `team`), açılan `message_id`/`thread_id`/`draft_id`, liste ve aramada `details` (klasör, sayfa, süzgeçler, `q`), adlar core'dan. İçerik yok; sayfa en çok 100, `has_more`. `skymail:manage` ya da `skymail:read`. |
| `GET /docs`, `GET /docs/openapi.json` | API belgesi (OpenAPI 3.1, `docs/` koddaki açıklamalardan üretilir). |

### Kimlik ve yetki

Her `/v1` isteği `Authorization: Bearer <token>` taşır. Token yerelde doğrulanır (`internal/oidc`, core'un kuralları; istek başına Keycloak'a çağrı yok): imza realm'in anahtarlarıyla (JWKS, önbellekte; RS256 ya da ES256), `iss` = `KEYCLOAK_REALM_URL`, `exp` (varsa `nbf`), `typ` = `Bearer`, `sub` UUID; `aud`'u `skymail` istemcisini adlandırmalı (yoksa 401) ve token'ın `azp`'si `skymail` olmalı (başka istemcinin token'ı 401). Ad ve roller token'ın claim'lerinden okunur (`name`, yoksa `given_name` + `family_name`; `resource_access.skymail.roles`). Anahtarlar 10 dakikada bir, token bilinmeyen bir `kid` taşıyınca hemen (10 saniyede en çok bir kez) yeniden okunur; Keycloak'a ulaşılamazsa elde olan anahtarlarla, son okumadan sonra en çok 1 saat, devam edilir; sonra ya da anahtarı elde olmayan token 503 alır. Açılışta realm'in keşif belgesindeki (`/.well-known/openid-configuration`) `issuer` `KEYCLOAK_REALM_URL` ile birebir karşılaştırılır (OpenID Connect Discovery §4.3): farklıysa `v1_token_issuer_mismatch` hata satırı ve `/readyz` 503; realm o an cevap vermiyorsa açılış beklemez, arka planda yeniden sorulur. Oturumu kapatılan kişinin token'ı süresi dolana dek (en çok 300 sn) geçer. SkyMail rolü gerekmez (bilet 35: her Member adres alabilir; `skymail` istemcisinin audience'ı herkesin token'ında): rolsüz token girer, ama yalnız kendisine ait olanı görür. Her uç kendi koşulunu ayrıca sorar:

| Ne | Kim | Ne açar |
|---|---|---|
| etkin kulüp adresi | adresi `active` olan herkes, rolü olsun olmasın | Benim postalarım (`/v1/me/…`); her istekte bakılır, adres bırakılınca token'ı beklemeden kapanır |
| `skymail:manage` | bütün YK | info@ / Sahipsiz, adresler |
| `skymail:read` | DK | her şeyi salt okur |
| `skymail:use` | YK | tek başına bir şey açmaz (bilet 35'ten beri); `/v1/me`'de listelenir |
| `skymail:addresses` | YK, ADMIN | yalnız kulüp adresleri (Adres ver, bırak, YK'dan çıkış sorusu, Exchange adımları, ayrılanın postasını halefe verme); posta okumaz: ekip kutusu ve kimsenin "Benim postalarım"ı açılmaz (Exchange'te alıcı yönetimi ile posta kutusu erişiminin ayrı olması gibi) |

`/v1/me` ve `/v1/me/address` dışındaki her uç rol ya da etkin adres ister; rolsüz ve adressiz token bunların hepsinde 403 alır (`TestEveryRouteNeedsARoleOrAnAddress` bütün rotaları dener).

Servisten servise iki uç var, ikisi de uygulama izni (ADR-0101): hesap silme komutu (`PUT /v1/account-erasures/{request_id}`, yalnız `core-erasure` servis hesabının `skymail:account:erase` rollü token'ı) ve Exchange işçisinin claim check'i (`GET /v1/exchange-commands/{id}`, yalnız `skymail-exchange-worker` servis hesabının `skymail:exchange` rollü token'ı). Kişinin token'ı rolü taşısa da 403. OpenAPI belgesinde `Service` etiketiyle ve `OAuth2Application` güvenlik şemasıyla listelenir.

### Hatalar

Hatalar `application/problem+json` (RFC 9457, ADR-0010): `type`, `title`, `status`, `detail`, `instance` ve uzantı olarak `code`, `message`, `params`.

## Olaylar

SkyMail core'un üyelik olaylarını RabbitMQ'dan **tüketir** (`EVENTS_ENABLED=true` iken; varsayılan kapalı): kuyruk `skymail.core`, sözleşme [`asyncapi.json`](asyncapi.json) (AsyncAPI 3.0, alıcı gözüyle), core'un yayıncı belgesinin kopyası `contracts/core.asyncapi.json` (sha256'sı `contracts/producers.json`'da). `EXCHANGE_ALIAS_MODE=auto`'da Exchange işçisine komut yayımlar (`skymail.commands`) ve sonucunu tüketir (`skymail.alias`); başka olay yayımlamaz. Öteki servisler arası iş HTTP iledir ve dışa giden her yazma bir çıkış kutusundan geçer:

| Yön | Ne | Nasıl |
|---|---|---|
| SkyMail → SkyNotify | Adres eklendi/kaldırıldı (`skymail.club-address-added`, `skymail.club-address-removed`), yeni posta (`skymail.digest`, `skymail.new`), ekip özeti (`skymail.team-digest`), kutu boyutu (`skymail.mailbox-size`) | `address_notices` çıkış kutusu, geçişle aynı işlemde; işçi `POST /v1/notifications`, `Idempotency-Key` ile ("Yeni posta bildirimi", "Üyelik, YK'dan çıkış sorusu, bildirim, hesap silme") |
| SkyMail → Keycloak | Kulüp e-postası yazma ve silme | `club_email_sync` çıkış kutusu, işçi, gece uzlaştırması ("Kulüp e-postası eşitlemesi") |
| SkyMail → core | Sahip Member mı, YK'da mı | Atamada ve saatlik denetimde `POST /v1/members/resolve` |
| core → SkyMail | Üyelik ya da hesap değişti (`core.member.joined|left`, `core.yk.joined|left`, `core.account.erasure_started`, `core.account.disabled|enabled`) | RabbitMQ `skymail.core`; SkyMail kişiyi core'a sorup saatlik denetimin kuralını yalnız onun adreslerine uygular ("core'un üyelik olayları (RabbitMQ)") |
| SkyMail → Exchange işçisi | Takma adı `info@`'ya ekle / kaldır (`skymail.alias.add|remove`) | `exchange_commands` giden kutusu, geçişle aynı işlemde; RabbitMQ `skymail.commands` (`EXCHANGE_ALIAS_MODE=auto`). Mesajda adres yok: işçi kaydı `GET /v1/exchange-commands/{id}`'den okur ("Exchange takma adları") |
| Exchange işçisi → SkyMail | Takma ad eklendi / kaldırıldı / eklenemedi (`skymail.alias.added|removed|failed`) | RabbitMQ `skymail.events` → `skymail.alias`; adres geçişi sonuçla aynı işlemde |
| core → SkyMail | Hesap silme | `PUT /v1/account-erasures/{request_id}` korunur. `core.account.erasure_requested` aynı işi `skymail.core` üzerinden isteyebilir. |
| SkyMail → core | Hesap silme makbuzu | `skymail.account.erasure_completed` yalnız olayla gelen istek için `skymail.events` üzerinden `core.erasure` kuyruğuna gider. |

Saatlik üyelik denetimi kaçan üyelik değişikliklerini yakalar ("Üyelik, YK'dan çıkış sorusu, bildirim, hesap silme").

## Ayrıntılı işleyiş

Davranışın ayrıntısı; her bölümün başında karar, bilet ve kodun yeri yazar.

### Adres eşlemesi

Kulüp adresi `ad.soyad@yildizskylab.com`, `info@`'nun Exchange takma adıdır (SPEC §5, ADR-0100 karar 3). Tablo `addresses`; adres küçük harf, harf/rakam/nokta/tire, `@`'ten önce en çok 64, yalnız `yildizskylab.com` (veritabanında da CHECK). Kulübün işlev adları ve kiracıdaki kutular (`info`, `postmaster`, `yk`, `dk`, `bildirim`, `kvkk` …) kişiye verilmez (400 `address.reserved`). Kişi başına en çok bir `pending` ya da `active` adres (benzersiz dizin).

| Durum | Anlamı | Nereden |
|---|---|---|
| `pending` | YK atadı, Exchange'te yok | yeni ya da `removed` adres atanınca; kaldırması istenmiş `released`/`available` adres atanınca |
| `active` | takma ad Exchange'te | `confirm-exchange`; `released`/`available` adres atanınca doğrudan (takma ad Exchange'te duruyor) |
| `released` | YK bıraktı, kişi üyelikten (`UYELER`) çıktı ya da hesabı yok/silindi; takma ad Exchange'te kalır, gelen posta sahipsiz, 12 ay (`quarantine_until`) yalnız aynı kişi geri alabilir. YK'dan çıkış tek başına bırakmaz | `release`, soru yanıtı `release`, saatlik üyelik denetimi, hesap silme |
| `available` | karantina bitti; herkese atanabilir | gece işi (her saat koşar, `EndQuarantines`) |
| `removed` | takma ad Exchange'ten kaldırıldı; posta geri döner. Süren karantina korunur | `request-removal` → sihirbaz → `confirm-removed` |

Karantinadaki adres başkasına 409 `address.quarantined` (`params.quarantine_until`); kullanılan adres 409 `address.taken`; kişinin zaten adresi varsa 409 `address.owner_has_address`; adımın durumu tutmuyorsa 409 `address.wrong_state` (`params.state`).

Her değişiklik aynı işlemde `audit_log`'a yazılır: kim (`actor_sub`; gece işi için boş), ne (`address.assigned`, `address.exchange_confirmed`, `address.released` (ayrıntıda `reason`: `yk`, `release_question`, `not_a_member`, `account_gone`, `account_erased`), `address.removal_requested`, `address.removed`, `address.cancelled`, `address.quarantine_ended`, `address.release_question_opened`, `address.release_question_answered`, `address.release_question_closed`, `address.owner_erasing`, `address.owner_erased`), hangi adres, ayrıntı (sahip, önceki durum, karantina sonu). Kulüp e-postası eşitlemesinin satırları (`club_email.*`, bilet 32) adresi değil kişiyi hedef alır. Saklama 3 yıl (SPEC §10; silme işi ayrı bilet).

### Üyelik, YK'dan çıkış sorusu, bildirim, hesap silme (bilet 35)

Kulüp e-postası kararı (ADR-0100'ün 2026-12-03 eki; tasarım K1, K2, K12, K13, K16). Kod: `internal/membership` (core'a soru, saatlik iş), `internal/addresses` (`membership.go`, `transitions.go`, `erasure.go`), `internal/notices` (SkyNotify), göç `20261204090000_membership`.

- **Atama uygunluğu:** `POST /v1/addresses` sahibi o an core'a sorar (`POST /v1/members/resolve`, core'un `members:read`'i, `skymail-service` token'ı; core `docs/club-members.md`). Önce SkyMail'in kendi retleri (biçim, kullanılıyor, karantinada, kişinin başka adresi var): bunlarda core'a hiç sorulmaz. Atanır: hesabı var, silinmekte değil, Member (`UYELER` ağacı), girişi açık; YK üyeliği koşul değil. Değilse 422 `address.not_a_member`, `params.reason`: `account_gone`, `erasing`, `not_a_member`, `disabled`. core yanıt vermezse, reddederse ya da `CORE_URL` yoksa hiçbir şey atanmaz: 503 `address.membership_unavailable` (`Retry-After` core'unki, yoksa 30). Silinmiş kullanıcı yer tutucusu (`00000000-0000-4000-8000-000000000000`) kimseye adres almaz. core'un o anki `yk` cevabı satırda kalır (`in_yk`, `owner_checked_at`). `confirm-exchange` da core'a yeniden sorar: kişi artık Member değilse (ya da silinmekte, girişi kapalı) 422 `address.not_a_member` (YK `DELETE` ile geri alır), core yanıt vermezse onay bekler (503), adres `pending` kalır.
- **Üyelik denetimi (saatlik):** `SKYMAIL_MEMBERSHIP_CHECK=off|dry-run|on`, varsayılan `dry-run`: core'a sorar, ne yapacağını sayıp günlüğe yazar (`membership_check`, `mode: dry-run`), hiçbir şeyi değiştirmez; açılışta ilk koşuların sayıları görülüp `on`'a geçilir. Her görev 15 dakikada bir bakar; saatte bir kez, saatin ilk fırsatında (`job_runs`; kuru koşunun satırı ayrı, aynı saatte `on`'a geçince yine koşar; danışma kilidiyle tek görev) bütün `active` sahipler core'a 100'erli sorulur (her koşu tam tur; birkaç yüz sahip saatte birkaç çağrı, core'un dakikada 60'lık bütçesinin çok altında). Önce herkesin cevabı alınır; core bir sayfada bile yanıt vermezse hiçbir şey değişmez ve 15 dakika sonra yeniden denenir. Saatlik çünkü üyelik değişikliği SkyMail'e olayla gelmiyor (RabbitMQ denetimi 2026-12-04, S3; Entra'nın eşitleme döngüsüne yakın): kişi üyelikten çıkınca adres en geç bir saatte bırakılır. Değişiklik artık core'un olayıyla da gelir (aşağıda, "core'un üyelik olayları"); saatlik tur güvenlik ağı olarak kalır. Sonra her adres, satırı kilitlenerek (karar tek yerde: `addresses.Predict`): hesap yok (`found:false`) → `released` (bildirim yok); silinmekte (`erasing`) → dokunulmaz, `owner_erasing` işaretlenir (Erasure bırakır); girişi kapalı (`enabled:false`) → hiçbir şeye dokunulmaz, `in_yk` da güncellenmez; Member değil → `released` ve bildirim; Member → `in_yk` güncellenir. Günlük satırı yalnız sayılar; metrik `skymail_membership_check_*` (`runs_total{result="ok|dry_run|held|failed"}`, son koşunun bırakma sayısı ve sınırı).
- **Toplu bırakma freni:** cevaplar toplandıktan sonra, uygulamadan önce bırakmalar sayılır; SkyMail'in son 24 saatte kendisinin yaptığı bırakmalarla (üyelikten çıkış, hesap yok; denetim kaydından, veritabanı saatiyle; YK'nın ve hesap silmenin bırakmaları sayılmaz) birlikte `max(5, sorulan sahiplerin %10'u)`'nu aşarsa hiçbir bırakma uygulanmaz (sınır bir günün: saatlik koşular her saat sınırı yeniden kullanamaz; `skymail_membership_check_recent_releases`) (her biri `release_held` sayılır), öbür sonuçlar (soru, işaret, `in_yk`) uygulanır, saat koşmuş sayılır (her 15 dakikada yeniden denenmez; sonraki saat yine sorar, sınır kalkana ya da core'un cevabı değişene dek yine tutar ve yine hata satırı yazar) ve yalnız sayıları taşıyan `membership_check_held` hata satırı yazılır. YK'nın bilerek yaptığı toplu temizlik için `SKYMAIL_MEMBERSHIP_MAX_RELEASES` (tam sayı) sınırın yerine geçer; iş bitince kaldırılır. Sektör karşılaştırması: Microsoft Entra Connect Sync'in "prevent accidental deletes" özelliği (Microsoft Learn, "Microsoft Entra Connect Sync: Prevent accidental deletes") bir eşitlemede silinecek nesne sayısı eşiği (varsayılan 500) aşınca dışa aktarımı durdurur, yöneticiye bildirir; yönetici eşiği bilerek yükseltir ya da o koşu için kapatır. Uyan: sayım uygulamadan önce, eşik aşılınca hiçbir silme uygulanmaz, bilinçli durum için ayar. Sapmalar: (1) eşik mutlak 500 değil, yüzde + taban (`max(5, %10)`): kulübün birkaç yüz adresinde 500 hiç tetiklenmez; (2) yalnız bırakmalar durur, yıkıcı olmayan değişiklikler (soru açma, işaret) sürer; (3) bildirim e-posta değil, hata satırı ve metrik (alarm yolu).
- **YK'dan çıkış sorusu:** `in_yk` true iken core false derse (kişi YK'dan çıktı) YK'ya soru açılır (`release_questions`; kişi ve adres başına tek açık soru). Adresler listesinde `release_question` (`id`, `opened_at`), süzgeç `release_question=open`; `in_yk=false` "YK'da değil". Yanıt `POST /v1/addresses/{address}/release-question` (`skymail:manage` ya da `skymail:addresses`): `release` → `released` (12 ay, bildirim); `keep` → soru kapanır, adres etkin kalır; kişi YK'ya dönüp yeniden çıkana dek yeniden sorulmaz. Yanıtsız soru açık kalır, adres etkin kalır (süre sınırı yok). Kişi YK'ya dönerse SkyMail kapatır (`returned_to_yk`); adres başka yoldan bırakılırsa (YK, üyelikten çıkış, hesap silme) kapanır (`address_released`). Bu sürümden önce adres yalnız YK üyesine verildiği için göç var olan `pending`/`active` satırlara `in_yk = true` yazar; bilinmeyen `in_yk` (null) çıkış sayılmaz. Açılış, yanıt ve kapanış denetim kaydına. YK'nın günlük özetindeki sayı bilet 19'la.
- **Bildirim:** adres `active` olunca (confirm-exchange ya da `released`/`available`'dan doğrudan) ve `released` olunca kişinin Primary'sine SkyNotify Bildirimi (`POST /v1/notifications`, `skymail-service` ve `skynotify:notifications:send`; tür `skymail.club-address-added` / `skymail.club-address-removed`, değişken yalnız `ClubAddress`, şablonları SkyNotify'ın Template seed'i yazar). Geçişle aynı işlemde `address_notices`'a yazılır, işçi 30 sn'de bir gönderir. SkyMail'in kendi anahtarı `skymail:<adres>:<geçiş>:<dönem>` (dönem: açılan/kapanan `address_periods` satırı; yalnız SkyMail'de): geçiş başına tek bildirim; SkyNotify'a `Idempotency-Key` ve kaynak olarak bildirimin rastgele kimliği gider (`skymail:<wire_key>`, yeniden denemede aynı): çift gönderim yok, SkyNotify'ın sakladığı anahtar kişiyi anmaz (bilet 20). Başarısızsa (SkyNotify ya da Keycloak düşük, tür henüz tohumlanmamış, rol yok) 1 dk'dan 1 saate büyüyen aralıkla yeniden denenir; 400 ya da başka istekle kullanılmış anahtar bırakılır; 72 saatte gitmeyen bırakılır. Bir kişinin bildirimleri sırayla gider. Bildirim ne olursa olsun adres işlemi geri alınmaz. Hesabı olmayan, silinen ya da core'un silmekte olduğunu söylediği (`owner_erasing`) kişiye gönderilmez; işçi göndermeden hemen önce satırın hâlâ durduğunu yeniden okur (hesap silme arada silmişse gitmez). Gönderilmiş ya da bırakılmış bildirim satırları 30 gün sonra saatlik süpürmede silinir (`PruneNotices`).
- **Bildirim kuyruğunun metriği** (RabbitMQ uyum denetimi S8): core'un `skylab_outbox_*` aileleri, aynı adla (ortak ölçüye tek ad; servis kazıma hedefinden ayrılır, `service` etiketi yok; core-backend `docs/outbox-metrics.md`). Adres ve posta bildirimleri tek kuyrukta, `kind` ayırır: `skylab_outbox_pending{outbox="address_notices",kind}` (gönderilmemiş, bırakılmamış), `skylab_outbox_oldest_pending_seconds{outbox,kind}` (en eskisinin kuyruğa girdiğinden beri; yalnız `SKYNOTIFY_URL` varken, yoksa kuyruk bilerek bekler), `skylab_outbox_given_up_total{outbox,kind,reason}` (bu görevin bıraktıkları: `expired` 72 / 12 saatte gitmedi, `refused` SkyNotify kesin reddetti; her tür ve neden açılışta 0). Göstergelerin okunamadığı her kazıma `skylab_outbox_read_errors_total`'ı artırır; son iyi okuma `skylab_outbox_last_read_timestamp_seconds`. Tasarım gereği bırakılanlar (`superseded`, `preference_off`, `notices_off`) sayılmaz. Bekçi eşiği: en eski bekleyen 3600 sn'yi aşarsa uyarı (bırakılmadan çok önce), `given_up_total`'ın her artışı uyarı. Etiketlerde kişi ve adres yok. İşçi bir partide aldığı bildirimleri sıralı (en eski önce) gönderir.
- **Hesap silme (adres kısmı):** `addresses.Store.EraseOwner` / `EraseOwnerTx` (bilet 20'nin Erasure komutu çağırır): `active` adres `released` (bildirimsiz, açık soru kapanır), `pending` adres geri alınır (DELETE gibi), kişiyi sahip olarak anan her satır (ve bekleyen satırın `previous`'u, soruları) Silinmiş kullanıcı yer tutucusuna çevrilir: kişi karantinadaki adresi geri alamaz. Bildirim satırları silinir. Yazdığı denetim satırları kişiyi anmaz. Kulüp e-postası eşitlemesinin isteği aynı işlemde boşalır (`want = null`) ve satır "silindi" diye işaretlenir (bilet 32); onay Keycloak eşitlemesini beklemez. Hesabın geri kalanı "Hesap silme (bilet 20)"de.
- **Taslaklar (karar bekliyor, varsayılan):** taslak adrese değil kişiye bağlıdır (`drafts.owner_sub`). Adres bırakılınca kişinin taslakları **silinmez**; etkin adresi yokken göremez ve gönderemez, kişiye **herhangi bir** adres (aynısı ya da başkası) atanınca yeniden görünür; bırakılan adres karantinadan sonra başkasına verilirse yeni sahip o taslakları hiç görmez; hesap silmede silinir (bilet 20). Karar tek yerde: `internal/addresses/transitions.go` `releaseDrafts`. "Bırakmada sil" kararı o fonksiyonun değişikliğidir (kişinin taslak satırları ve Graph kopyaları, gitmiş olabilecekler hariç).

Adresi olmayan YK üyeleri: `GET /v1/members/yk` (`skymail:manage` ya da `skymail:addresses`) core'un `GET /v1/members/yk`'sini (bütün sayfalar) okur, açık hesapları alır, `pending`/`active` adresi olanları çıkarır, kalanları core'a `POST /v1/members/resolve` ile sorar ve yalnız adres verilebilenleri (üye, açık, silinmiyor; yalnız üst `/YK`'da olan üye değildir) soyada göre Türkçe sırayla döner; biçim `GET /v1/members` ile aynı. Ön yüzde "Adres ver" penceresi arama yazılmadan bu listeyi gösterir. YK üyesinin arama sınırından (dakikada 20) düşer; core yanıt vermezse `503 members.unavailable`.

### core'un üyelik olayları (RabbitMQ)

ADR-0071 ve ADR-0100'ün 2026-12-04 ekleri; core `docs/core-events.md`. core kişi Member ya da YK olunca, olmaktan çıkınca, hesap silmesi başlayınca ve kaydettiği kişinin hesabı Keycloak'ta kapanıp açılınca `core.events`'e olay yayımlar (yönlendirme anahtarları `core.member.joined|left`, `core.yk.joined|left`, `core.account.erasure_started`, `core.account.disabled|enabled`; CloudEvents türü `com.yildizskylab.` önekli, kaynak `https://api.yildizskylab.com`; `data` yalnız `{sub, version}`). SkyMail bunları `skymail.core` kuyruğundan okur.

- **Hesap erişim kapısı:** `core.account.erasure_started` önce kişiyi `/v1`'de engeller (`account_blocks`, olayın işleminde; adresi olsun olmasın, denetim kipi ne olursa olsun; bu olay her zaman kaydedilir). `core.account.disabled|enabled`'da SkyMail core'a sorar, kapalı hesabı engeller, açılanın engelini kaldırır (yine olayın işleminde, her zaman kaydedilir). Ayrıntı aşağıda, "Hesap erişim kapısı".
- **Ne yapılır:** olayın kişisinin etkin adresi yoksa olay işsizdir (`unrelated`, core'a sorulmaz). Varsa SkyMail core'a o kişiyi sorar (`POST /v1/members/resolve`) ve saatlik denetimin kuralını yalnız onun adreslerine uygular (`membership.Job.Person`; karar yine `addresses.Predict`). Olayın türüne değil core'un o anki cevabına bakılır: olayların sırası önemsiz. Kip saatlik denetiminkidir (`SKYMAIL_MEMBERSHIP_CHECK`): `dry-run` yalnız sayar, `off` olayları işsiz sayar.
- **Tek işlem:** olayın tüketildi kaydı (`consumed_events`) ve adres değişikliği (`addresses.Store.ApplyMembershipIn`: bırakma, soru, işaret, bildirim ve Club e-mail kuyruğu) aynı veritabanı işlemindedir: ikisi birlikte yazılır ya da hiçbiri (ADR-0071 karar 6).
- **Fren:** olayla yapılacak bir bırakma, son 24 saatte SkyMail'in kendi yaptığı bırakmalarla (`audit_log`, denetiminki dahil; denetimin freniyle aynı pencere) denetimin sınırını (`max(5, sahiplerin %10'u)` ya da `SKYMAIL_MEMBERSHIP_MAX_RELEASES`) geçecekse yapılmaz (`release_held`, `membership_event_release_held` hata satırı); bir sonraki saatlik denetim kendi freniyle karar verir (Microsoft Entra "accidental deletions"). Sayım ve bırakma bırakma kilidi altında (`ReleaseLockName`, işlem danışma kilidi): olay kilidi kendi işleminde dener (`pg_try_advisory_xact_lock`), başkası tutuyorsa olay geçici hatadır ve yeniden denenir; saatlik denetim aynı kilidi en çok 1 dakika bekler. Tutulan bırakmalar `skymail_membership_releases_held_total{by="check|event"}`'tedir; bekçi son 24 saatte artınca uyarır (`tutulan:skymail`).
- **Tüketici:** ortak modül `github.com/skylab-kulubu/skykit-go/events` (core'un tüketicisiyle aynı kod; SkyMail'e özgü olan `EVENTS_ENABLED`, bağlantı adı `skymail-backend` ve yeniden deneme exchange'i `skymail.retry`, `cmd/skymail-backend/events_settings.go`): elle ack, `consumed_events`'te tekrar eleme (30 gün), zehirli mesaj DLQ'ya (`skymail.core.dlq`), geçici hata süreç içinde 1 ve 5 sn sonra, sonra gecikmeli yeniden deneme: kopya `skymail.retry`'a (`skymail.core.retry.10s|1m|10m|1h` bekleme kuyrukları, TTL ve ölü mektupla geri), dördü de geçerse DLQ. Kopyalar tek yayın bağlantısında (`skymail-backend-publisher`) tek confirm kanalıyla gider; bellek ya da disk alarmında bağlantı bloklanınca kopya hemen hata verir, hiçbir çağrı 10 sn'den uzun beklemez. TLS: `RABBITMQ_TLS=true` (port 5671, zincir `RABBITMQ_CA_CERT_FILE`'a, ad `RABBITMQ_HOST`'a karşı doğrulanır).
- **Bağlantı:** `EVENTS_ENABLED=true` ve `RABBITMQ_*` (aşağıda); kapalıyken (varsayılan) RabbitMQ'ya bağlanılmaz, `consumed_events` temizliği yine koşar. Açıkken `CORE_URL` şarttır. Broker kapalıysa SkyMail açılır, arka planda yeniden bağlanır. SkyMail'in RabbitMQ kullanıcısı kuyruk ya da exchange kuramaz. Silme yanıtı için `skymail.events` üzerindeki yazma izni yalnız `skymail.account.erasure_completed` anahtarını kapsar.
- **Sözleşme:** `asyncapi.json` (alıcı gözüyle: `skymail.core` `receive`, `skymail.retry` `send`); CI `scripts/asyncapi` ile belgeyi, örnekleri ve CloudEvents kuralını denetler, `internal/coreevents` testi örnekleri SkyMail'in çözücüsünden ve işleyicisinden geçirir. Yayıncı tarafı: core'un `asyncapi.json`'unun kopyası `contracts/core.asyncapi.json`, özeti `contracts/producers.json`'da sabit (core-backend'in kalıbı); CI `scripts/asyncapi/upstream.cjs` ile kopyayı özetle karşılaştırır, `TestProducerExamplesAreReadBySkyMail` core'un `core.events` örneklerini SkyMail'in çözücüsünden ve işleyicisinden geçirir; e-skylab'ın gece işi özeti core'un main'iyle karşılaştırır. Çözücü CloudEvents AMQP bağlamasının iki kipini de okur (yapılı ve ikili, `cloudEvents_*` başlıkları).
- **Metrik:** `skylab_events_*` (tüketici: bağlantı, işlenen, DLQ, yeniden deneme; core'la aynı aile, kazıma hedefi ayırır), `skymail_core_events_total{type,result="checked|no_address|check_off|unknown_type"}` (`type` her zaman CloudEvents türü, ör. `com.yildizskylab.core.member.left`), `skymail_core_event_outcomes_total{outcome}`, `skymail_membership_releases_held_total{by}`; bilinen tür ve sonuçların serileri 0'dan başlar, sayaçlar olayın işlemi commit edilince artar (`events.AfterCommit`). Günlük: `core_member_event` (tür, olay kimliği, sayılar; kişi yok).

### Exchange takma adları: giden kutusu ve sonuçlar (bilet 10)

Adres geçişinin Exchange tarafı. `EXCHANGE_ALIAS_MODE=manual` (varsayılan) bugünkü elle yol: YK Exchange planındaki takma adı ekler ya da kaldırır, "Exchange'te eklendi" / "Exchange'ten kaldırıldı" der; hiçbir komut yazılmaz. `auto`'da aynı geçişler komut yazar, Exchange işçisi (`skymail-exchange-worker`, aşağıda) uygular, sonucu aynı geçişi yürütür. Elle uçlar iki kipte de çalışır; elle onay yoldaki komutu `superseded` yapar.

- **Giden kutusu** (`exchange_commands`): komut geçişle aynı işlemde yazılır. Atama `pending` → `add`; kaldırma isteği → `remove`; `removed` adresin yeniden ataması → `add`; bırakma Exchange'e dokunmaz (takma ad 12 ay kalır). Bekleyen atamanın geri alınması (DELETE, hesap silme): hiç denenmemiş `add` `superseded`; broker'a gitmiş olabilecek (yayımlanmış, başarılı, süresi geçmiş ya da onayı alınamamış) `add`'in arkasından `remove`. Adres başına artan `version`; satır durumu `pending` → `published` → `succeeded` | `failed` | `expired` | `superseded`; `expires_at` = oluşturma + 3 saat.
- **Aktarıcı** (`internal/exchangesync`): adres başına yalnız en eski bitmemiş komut yayımlanır; komutta adres yok (yalnız `version` ve `expires_at`; `internal/exchangecmd`), `skymail.commands`'a publisher confirms + mandatory, ayrı yayın bağlantısı (`skymail-backend-exchange-relay`, `skykit-go/events`'in `MessagePublisher`'ı; `RABBITMQ_TLS=true` ise TLS); geri dönen, reddedilen ya da onaysız yayın 1 sn → 5 dk üstel beklemeyle yeniden denenir, vazgeçilmez (komutun süresi dolar, süpürücü yenisini yazar).
- **Sonuçlar** (`skymail.alias`, `skykit-go/events` tüketicisi; tekrar `consumed_events`'te elenir): `added` ve adres hâlâ bu komutun `pending`'i → confirm-exchange'in geçişi (core'a yeniden sorulur, kulüp e-postası eşitlemesi, bildirim; core sahibin artık alamayacağını söylerse adres `pending` kalır, `address.exchange_not_confirmed` denetim satırı, YK geri alır); `removed` ve kaldırma istenmiş → confirm-removed'ın geçişi; `failed` → komut `failed` + neden, adres değişmez, `address.exchange_failed` denetim satırı. Eski (`version` küçük) ya da `superseded` komutun sonucu yalnız kaydedilir. core yanıt vermezse sonuç geçici hatadır, yeniden denenir.
- **Süpürücü** (5 dk, danışma kilidi): süresi geçen `pending`/`published` komutu `expired` yapar; Exchange işi bekleyen ve yolda komutu olmayan adrese yeni komut yazar (aynı işlemin son komutu `failed` ya da `succeeded` ise yazmaz: YK'nın "yeniden dene"si ya da elle yol); 90 günden eski bitmiş komutları siler (adresin sonuncusu kalır).
- **Claim check** (e-skylab ADR 0104): işçi komutun kaydını `GET /v1/exchange-commands/{id}`'den okur (`id` = `cloudEvents_id`). Uygulama izni (ADR 0101): yalnız `skymail-exchange-worker` servis hesabının, `skymail` için verilmiş, `skymail:exchange` rollü token'ı; kişinin token'ı 403. Yalnız canlı komut (`pending` ya da `published`, `expires_at` geçmemiş) `{id, operation, address, version, expires_at}` döner; bitmiş, geri alınmış ya da süresi geçmiş komut `410` (işçi uygulamaz, sonuç yollamaz), bilinmeyen `404`. Çağıran istemci başına dakikada 600 istek. Günlükte yalnız komut kimliği.
- **Uçlar:** `GET /v1/addresses` satırında `exchange` (`auto`'da; `manual`'da `null`): `{"state": "pending"|"published"|"succeeded"|"failed"|"expired", "reason": …}`. `POST /v1/addresses/{address}/exchange-retry` (YK; DK 403): son komutu kalıcı hatayla düşen ya da süresi geçen adres için yeni komut; `manual`'da 409 `address.exchange_manual`, yolda komut varken `address.exchange_in_progress`, iş yoksa `address.no_exchange_work`.
- **Sözleşme:** `asyncapi.json` (`sendAliasCommands`, `receiveAliasResults`) ve işçinin `exchange-worker/asyncapi.json`'u; CI `scripts/asyncapi/pair.cjs` ile iki yönü denetler (arka ucun komut örnekleri işçinin `receive` şemasına, işçinin sonuç örnekleri arka ucunkine; tersi de); Go testleri her iki tarafın örneklerini öbürünün çözücüsünden geçirir.
- **Metrik:** `skylab_outbox_pending{outbox="exchange_commands",kind="add|remove"}`, `skylab_outbox_oldest_pending_seconds` (yayımlanmayı bekleyen; 3600 sn üstü alarm), `skymail_exchange_commands_published_total{type}`, `skymail_exchange_command_publish_failures_total{reason}`, `skymail_exchange_results_total{result,outcome}`, `skymail_exchange_command_failures_total{reason}` (her artış YK'yı bekleyen bir adres), `skymail_exchange_commands_expired_total`, `skymail_exchange_commands_resent_total`, `skymail_exchange_publishing_connected|blocked`. Günlükte adres yok.
- **`manual` → `auto` geçişi:** (1) ops topolojisi ve kullanıcılar (hub yaması: `skymail.commands`, `skymail.events`, `skymail.exchange` + DLQ + bekleme kuyrukları, `skymail.alias` + DLQ + bekleme kuyrukları; SkyMail'in kullanıcısına write `skymail.commands`, read `skymail.alias`). (2) İşçi kurulur (önce `fake`, production'da `prova` GEÇTİ'den sonra `exo`). (3) Keycloak'ta `skymail-exchange-worker` istemcisi ve `skymail:exchange` rolü (e-skylab-keycloak). (4) Arka uçta `EXCHANGE_ALIAS_MODE=auto`, yeniden dağıtım. Açılışta bekleyen adresler (`pending`, kaldırması istenmiş) süpürücünün ilk turunda (en geç 5 dk) komut alır. Geri dönüş: `EXCHANGE_ALIAS_MODE=manual` + işçiyi durdur; kuyruktaki komutlar süresi dolunca uygulanmaz, elle yol aynen çalışır.

### Kulüp e-postası eşitlemesi (bilet 32)

Tasarım K6, K11, §5 (ADR-0100'ün 2026-12-03 eki): adres hesapta yalnız `active` iken durur; kaynak SkyMail. Keycloak tarafı e-skylab-keycloak'ın `sky-club-email` ucu (`docs/sky-club-email-api.md`: `PUT/DELETE /realms/{realm}/sky-club-email/v1/users/{sub}`, `GET …/v1/users?after=&max=`), `skymail-service`'in client credentials token'ı ve kendi `club-email:write` uygulama izniyle. Kod: `internal/addresses/clubemail.go` (istek), `internal/clubemail` (istemci, işçi, uzlaştırma, metrik), göç `20261204110000_club_email_sync`.

- **Çıkış kutusu:** `club_email_sync`, kişi başına bir satır: `want_address` (hesapta olması istenen), `want_version`, `synced_address` (hesapta olduğu bilinen), `synced_version`, `attempts`, `next_attempt_at`, `last_error_class`, `updated_at`, `owner_erased`. Adres geçişiyle aynı işlemde yazılır: `pending → active` (confirm-exchange) ve `released`/`available → active` → `want = adres`; `active → released` (YK bıraktı, soru yanıtı, üyelikten çıkış, hesap yok, hesap silme) → `want = null`. `pending` hiç yazılmaz; öbür geçişler dokunmaz. İstek değişince hemen yeniden denenir, eski hataları unutulur; yeni bir adres isteği hesapta bilinen değeri de unutur (`synced = null`): her yeni istek bir kez daha yazılır (idempotent `PUT`), sonucu bilinmeyen bir yazımdan sonra geri verilen adres hesapta eksik kalmaz. Göç, bu sürümden önce etkin olan adresleri istenen olarak yazar. Hiçbir şey istenmeyen ve hesapta da olmayan satır silinir (işçi o an yazıyorsa onun sonraki geçişinde ya da saatlik süpürmede).
- **İşçi** (`on`, 30 sn, danışma kilidiyle tek görev, `FOR UPDATE SKIP LOCKED`, geçiş başına en çok 50 kişi): `want ≠ synced` → `want` doluysa `PUT`, boşsa `DELETE ?address=synced`. Başarıda hesapta olan yazılır (`synced`), sonradan değişen istek hemen sırada. Başarısızlık `last_error_class`'a (Keycloak'ın kodu: `address_taken`, `address_is_primary`, `address_is_personal`, `invalid_address`, `user_not_found`, `club_email_changed`, `forbidden`, …; ya da `network`, `timeout`, `server_error`, `token`) yazılır, 1 dakikadan 1 saate büyüyen aralıkla (ya da daha uzunsa Keycloak'ın `Retry-After`'ıyla) yeniden denenir. Kişi gerektiren sınıflar hata satırı (`club_email_sync_refused`, alarm), geçici olanlar (`ownership_unavailable` 503, ağ, zaman aşımı, 5xx, token) uyarı; ilk geçici hata o satıra yazılır ve geçişi bitirir (öbürleri dokunulmadan sonraki geçişi bekler). `429 rate_limited` geçişi durdurur, kimseyi başarısız saymaz, `Retry-After` kadar bekler. Yolda bir yazım varken bırakılan adres de silinir: yazım başarılıysa yazılan değer `synced` olur; sonucu bilinmiyorsa (ağ, zaman aşımı, 5xx; `ownership_unavailable` "hiçbir şey yazılmadı" demektir, sayılmaz) yine `synced` yazılır; sonraki geçiş koşullu `DELETE` atar (yazılmamışsa hiçbir şey silinmez).
- **Gece uzlaştırması** (`on` ve `dry-run`; günde bir, İstanbul 05:00'ten sonra ilk fırsatta (üyelik denetimi saatlik koşar, bıraktığı adres çıkış kutusundadır); `job_runs`, danışma kilidi): önce SkyMail'in etkin adresleri ve çıkış kutusu, sonra Keycloak'ın listesinin tamamı okunur (bir sayfa gelmezse koşu düşer, hiçbir şey değişmez, 15 dakika sonra yeniden). Keycloak'ta fazla → `want = null`; eksik ya da farklı → `want = adres`; `synced` listede görülen. Çıkış kutusunun zaten bildiği fark değişiklik sayılmaz (işçi yazıyor). Silinmekte olan (`owner_erasing`) kişinin isteği değişmez, sayılmaz. Her değişiklik kendi işleminde, kişi ya da satırı okunduktan sonra değiştiyse dokunulmaz (`moved`, ertesi gece). `club_email.reconciled` denetim satırı (`kind`: `missing`, `extra`, `different`, `stale`).
- **Toplu değişiklik freni:** uzlaştırmanın değiştireceği kişilerden hesabı SkyMail'den farklı olanlar (`missing`, `extra`, `different`; yanlış inanç `stale` sayılmaz) uygulamadan önce sayılır; `max(5, karşılaştırılan kişilerin %10'u)`'nu aşarsa hiçbiri uygulanmaz, gün koşmuş sayılır, `club_email_reconcile_held` hata satırı (yalnız sayılar) ve `skymail_club_email_reconcile_runs_total{result="held"}`. Bilinçli düzeltme için `SKYMAIL_CLUB_EMAIL_MAX_CHANGES`, iş bitince kaldırılır. Sektör karşılaştırması üyelik denetiminin freniyle aynı (Microsoft Entra Connect Sync "prevent accidental deletes"). Sapmalar: Entra'nın eşiği dışa aktarımda her kaynaktan gelen silmeyi sayar; burada fren yalnız gece uzlaştırmasındadır, adres geçişlerinden gelen silmeler (`want = null`) üyelik denetiminin toplu bırakma freninin altındadır; eşik yüzde + taban; silmeler kadar yazımlar da sayılır; bildirim hata satırı ve metrik.
- **Bayrak** `SKYMAIL_CLUB_EMAIL_SYNC`: `off` (varsayılan; Keycloak'a hiç gidilmez, çıkış kutusu birikir: SkyMail Keycloak'ın ucundan önce yayınlanabilir), `dry-run` (gece listeyi okur, farkı sayar, yazacağı her adresi `PUT ?check=true` ile denetler, sonuçları `checks`'te sayar; Keycloak'a da veritabanına da yazmaz, `job_runs`'ta ayrı satır), `on`.
- **Hesap silme:** `EraseOwnerTx` aynı işlemde `want = null` yapar ve satırı `owner_erased` işaretler: işçinin o kişi için yazdığı denetim satırları Silinmiş kullanıcı yer tutucusunu anar; hesapta bir şey kalmayınca satır silinir. Onay eşitlemeyi beklemez.
- **Adresler ekranı:** `GET /v1/addresses` (ve adres uçlarının yanıtları) etkin adreste `account_sync` taşır: `synced`, `pending` ("Hesaba yazılıyor"), `failed` + `error_class` ("Hesaba yazılamadı: adres başka bir hesapta" `address_taken`). `GET /v1/me/address` aynı durumu `error_class`'sız verir (nedeni YK'nın). Öbür durumlarda ve bayrak `on` değilken (`off`, `dry-run`: hiçbir şey yazılmaz) `null`.
- **Denetim kaydı:** `club_email.written`, `club_email.deleted` (Keycloak yazımı ya da silmeyi aldı), `club_email.reconciled`; hedef kişinin `sub`'ı (silinmişse yer tutucu), ayrıntıda sürüm ya da tür. Adres yok.
- **Metrik** (`/v1/metrics`): `skymail_club_email_sync_mode`, `skymail_club_email_sync_pending` (bekleyen kişi), `skymail_club_email_sync_oldest_pending_seconds` (en eskisi; 3600'ü aşınca alarm; yalnız `on`'da, `off`/`dry-run`'da kuyruk bilerek bekler), `skymail_club_email_sync_failing{class}`, `skymail_club_email_sync_requests_total{op,result}`, `skymail_club_email_sync_errors_total{op,class}`, `skymail_club_email_reconcile_runs_total{result}`, son koşunun `…_reconcile_diff`, `…_reconcile_changes`, `…_reconcile_change_limit`. İşçi, bekleyen biri bir saati geçince saatte en çok bir kez `club_email_sync_stuck` hata satırı yazar. Günlük, metrik ve denetim kaydı adres taşımaz (`sub` ve sınıf).

### Hesap silme (bilet 20)

ADR-0051 (core silmeyi yönetir), ADR-0100 karar 9 ve 2026-12-03 eki, ADR 0101 (uygulama izni); sözleşme core `docs/account-erasure-command.md`. Kod: `internal/erasure` (iş), `internal/erasuretoken` (token), `internal/handlers/account_erasure.go` (uç), `internal/send/erasure.go` (taslaklar), adres kısmı `internal/addresses/erasure.go` (bilet 35). Göç `20261204160000_account_erasure`.

- **Uç:** `PUT /v1/account-erasures/{request_id}`, gövde `{"request_id", "subject_id", "emails"}` (tam bu üç alan, en çok 4 KB; `subject_id` küçük harf UUID, Silinmiş kullanıcı olamaz; `emails` 0–3 düz adres). `/v1` grubunun kişi denetiminden (SkyMail'in kendi istemcisinin kişi token'ı) önce kayıtlı; token yerelde realm'in anahtarlarıyla doğrulanır (imza, `iss` = `KEYCLOAK_REALM_URL`, `exp`), sonra `azp` = `client_id` = `core-erasure` (servis hesabı), `aud` ∋ `skymail`, `resource_access.skymail.roles` ∋ `skymail:account:erase`. Çağıran istemci başına dakikada 60 komut (429). Yanıtlar: 200 makbuz (`request_id`, `status: completed`, `completed_at`, `counts`; tekrar aynı bayt), 202 `in_progress` (+`Retry-After: 30`; info@'da silinecek taslak kaldı), 400 `invalid_erasure_command`, 401 `erasure_unauthorized`, 403 `erasure_forbidden`, 409 `subject_not_blocked`, 429 `erasure_rate_limited`, 503 `token_keys_unavailable` / `subject_block_unverifiable` / `mailbox_unavailable` / `erasure_store_unavailable` (+`Retry-After`). Hiçbir yanıt gövdeden değer yazmaz; günlükte yalnız komutun kimliği (`erasure_request_id`), isteğin kimlikleri ve sabit kod.
- **Kişi gerçekten siliniyor mu:** SkyMail Redis'teki hesap erişim işaretini okumaz (SkyMail'in kendi kapısı var: aşağıda, "Hesap erişim kapısı"). Onun yerine kendi servis hesabıyla core'a sorar (`POST /v1/members/resolve`): `erasing: true` ya da `found: false` (core onu artık tanımıyor: silinmiş) ise silinir; `found: true, erasing: false` (canlı hesap, girişi kapalı olan dahil) 409; core cevap vermezse 503 (`CORE_URL` yoksa `Retry-After: 300`). Çalınmış bir `core-erasure` sırrı canlı birinin verisini sildiremez: işaretin kaynağı core'dur, SkyMail ona ayrı kimlikle sorar. Sapma: sözleşme §5 kural 2 işareti Redis'ten okumayı söyler; SkyMail için kaynağın kendisine sormak seçildi (yeni Redis bağı ve ACL kullanıcısı gerekmez).
- **Önce taslaklar (Graph):** kişinin taslakları ve ekip taslaklarından kişinin kulüp adresinden yazılmış olanlar (onları adresin sahibinden başkası gönderemez) info@'nun Taslaklar'ından kalıcı olarak silinir (Graph `permanentDelete`: Kurtarılabilir Öğeler'in "purges"una; düz `DELETE` Silinmiş Öğeler'e taşırdı, Outlook'ta herkes görürdü), her biri kendi kilidiyle ve `DiscardDraft`'ın kuralıyla: info@'da taslak değilse ya da yoksa yalnız satırı unutulur; gönderimi gitmiş olabilecek taslak (gönderimi `failed` değil) gönderilmiş kopyadır, info@'dan hiç silinmez. Süre: yanıt isteğin gelişinden 8 sn içinde (token denetimi ve core'un cevabı dahil; core 15 sn bekler, sözleşme 10 der); taslaklar bundan 1 sn önce durur, Graph ve veritabanı çağrıları o son tarihle biter, kalanlar için 202 (core aynı komutu yeniden yollar). Süre token denetiminde bittiyse core'a sorulmadan 202. Sayılar makbuz satırında birikir (`completed_at` boş). Graph düşükse 503 `mailbox_unavailable`, başka hiçbir şeye dokunulmaz.
- **Sonra tek işlem** (istek kimliğinin danışma kilidiyle; makbuz aynı işlemde):
  - Adresler (`EraseOwnerTx`, bilet 35): etkin adres `released` (bildirimsiz), bekleyen geri alınır, sahip ve sorular Silinmiş kullanıcı; Club e-mail isteği boşalır (`want = null`), Keycloak'ı beklemez. **Geçici istisna:** `club_email_sync` satırı, Keycloak'taki değer silinene dek kişinin `sub`'ını taşır (işçi değeri o hesaptan silmek için kullanır; satır `owner_erased`, istenen değer boş); işçi Keycloak'tan sildirince satır silinir ve kişiyi anan hiçbir satır kalmaz (testte bütün tablolar taranır). Kimlik zaten en son silindiği için (ADR-0051) bu satır hesabın kendisinden uzun yaşamaz; işçi kapalıysa (`SKYMAIL_CLUB_EMAIL_SYNC=off`) silinen hesapla birlikte gider, gece uzlaştırması kalanı temizler.
  - Dönemler (`address_periods`) tarihleriyle kalır, `owner_sub` boş: o dönemlerin postası kimsenin değildir (sınıflama böyle okur).
  - Görünüm: `access` içindeki `person:<sub>` satırları silinir, durumları (`message_states`) onlarla gider. Artık hiçbir kişinin görmediği ileti ekibe geçer: `team`, `unowned`, ekip durumunda okunmuş ve arşivde (kişinin eski postası YK'nın Açık'ını doldurmaz; arama ve Arşiv'de, atanabilir). Başka birinin hâlâ gördüğü iletiye ekip eklenmez.
  - Silinir: imza (`person:<sub>`), kişiye verilen atamalar, ayrılan ya da halef olduğu yeniden atamalar (ayrılanın atamaları düz atama olarak kalır), kalan taslak satırları, son dakikanın gönderim istekleri (`send_requests`).
  - Gönderim kayıtları kalır (sayım ve denetim): `sender_sub`, `Idempotency-Key` ve istek özeti boş (sınıflama boş göndereni silinmiş sayar). `from_address` kalır: kulübün adresidir ve ileti info@'da o adresle durur. Son beş dakikanın yükleme satırları (`send_attempts`) kutunun sınırına sayılmaya devam eder, Silinmiş kullanıcı adına.
  - Kişiyi "yapan" olarak anan her sütun Silinmiş kullanıcı olur (boş değil: bu sütunlarda boş "SkyMail'in kendisi" demek): `assignments.assigned_by`, `reassignments.assigned_by`/`revoked_by`, ekip durumunun `updated_by`'ı, ekip imzasının ve ekip taslaklarının `updated_by`'ı, `release_questions.answered_by`, `addresses.assigned_by`/`removal_requested_by` (ve `previous` içindekiler), denetim kaydının `actor_sub`'ı, `target`'ı ve ayrıntıdaki değerler (`person:<sub>` → `person:<yer tutucu>`).
  - Hiçbir ileti silinmez (ADR-0100 karar 9). Komutun taşıdığı okul/kişisel/Primary adresleri kullanılmaz: SkyMail satırlarını `sub`'la tutar, info@'nun postası silinmez.
- **Sayılar** (`counts`, core kanıt olarak saklar; kişi verisi yok): `addresses_released`, `addresses_cancelled`, `addresses_anonymized`, `address_periods_cleared`, `access_rows_deleted`, `messages_given_to_team`, `assignments_deleted`, `reassignments_deleted`, `signatures_deleted`, `drafts_deleted_from_mailbox`, `drafts_forgotten`, `sends_cleared`, `actor_columns_replaced`, `audit_lines_changed`.
- **Tekrar gelen HTTP komutu** tamamlanmış makbuzu doğrudan döndürür. Makbuzu olmayan aynı kişi için ikinci istek (ör. yedekten dönüş sonrası yeniden oynatma) aynı işi yeniden yapar ve bulamaz: sayılar sıfır.
- **SkyNotify'a giden anahtarlar:** SkyNotify bir Bildirimin `Idempotency-Key`'ini ve kaynağının `ref`'ini süresiz tutar ve kendi hesap silmesi onlara dokunmaz. SkyMail'in kendi anahtarı (`address_notices.idempotency_key`) kişiyi ya da adresi anar ve yalnız SkyMail'de kalır (kendi çift kayıt engeli; hesap silmede satırla gider); SkyNotify'a ikisinin yerine bildirimin rastgele kimliği gider (`skymail:<wire_key>`, her yeniden denemede aynı). Satır silinince o kimlik kimseye bağlanmaz.
- **Yarış:** kişinin oturumu komuttan önce kapatılmıştır (ADR-0051 sırası), ama elindeki access token süresi dolana dek (en çok 300 sn) yerel doğrulamadan geçer. Komut, core "siliyorum" dedikten sonra ve ilk taslak silinmeden önce kişiyi engeller (`account_blocks`, kaynak `erasure_command`; olay önce geldiyse satır zaten vardır): o andan sonra `/v1` ona 401 verir, silmeden sonra hiçbir yazısı kalmaz.

#### Hesap silme isteği ve yanıtı

`core.account.erasure_started` yalnız erişimi engeller ve üyelik denetimini tetikler. Silme işi ayrı bir istekle başlar. `core.account.erasure_requested` mesajında yalnız `request_id` ve `sub` bulunur. SkyMail core’dan adres istemez. Her yeni teslimde `POST /v1/members/resolve` üzerinden silmenin sürdüğünü veya hesabın artık tanınmadığını doğrular. Canlı ya da yalnızca devre dışı bir hesap, eksik yanıt ve geçici bağlantı hatası yeniden denenir. Biçimi, kaynağı veya şeması geçersiz mesaj mevcut hata kuyruğuna gider.

HTTP ve olay yolu aynı istek kilidini kullanır. Olayla silme açıkken her hizmet örneği hazırlık için gerektikçe en çok iki ek PostgreSQL bağlantısı açar. Biri taslak kilidini tutarken diğeri satırı ve sayacı aynı işlemde günceller. Her örnek tek seferde bir hazırlık yapar. Meşgulse teslim yeniden denenir ve HTTP isteği 202 alır. Posta kutusu taslak durumunu açıkça bildirmezse yerel satır korunur. Graph taslağı silip yerel işlem geri alınırsa satır da korunur. Sonraki denemede Graph artık taslağı bulamıyorsa sayaç `drafts_forgotten` artar. Erişim engeli ilk taslaktan önce kalıcı olur. Taslaklar süreye sığmazsa ilerleme korunur ve teslim yeniden denenir. Makbuz zaten varsa aynı sayılar kullanılır. Tamamlanan işin makbuzu, `consumed_events` kaydı ve `account_erasure_replies` satırı aynı işlemde kesinleşir. Eski bir makbuzda `drafts_deleted_from_mailbox` yoksa bu sayaç yanıtta sıfırdır.

Yanıt yalnız `request_id`, UTC `completed_at` ve yukarıdaki 14 sayacı taşır. Kimliği, istek ve tetikleyen olay kimliklerinden türetilen UUIDv5'tir. Tekrar teslim aynı kimliği üretir. Core'un yeni bir yayımı yeni bir yanıt alır. `skymail-backend-erasure-relay` yalnız kendi tablosunu ve bağlantısını kullanır. Broker onayı gelmeden satır silinmez. Bekleyen yanıtlar `skylab_outbox_pending{outbox="account_erasure_replies",kind="erasure_completed"}` ölçüsünde görünür. Yayım açıksa en eski yanıtın yaşı da ölçülür. [Hesap silme olayının sözleşmesi](https://github.com/skylab-kulubu/e-skylab/blob/main/docs/adr/0106-account-erasure-reaches-services-over-rabbitmq-as-an-event-with-a-claim-check-and-core-tracks-their-replies.md) geçiş sırasını açıklar.

- **Hazırlık** sırasında `20261212223000_account_erasure_replies` göçü uygulanır. İki yeni anahtar da varsayılan olarak kapalıdır. Core'un karşılık gelen sözleşmesi yayımlandığında `contracts` kopyası ve özeti birlikte güncellenir. `scripts/asyncapi/pair.cjs` ile iki yöndeki işlemler ve Exchange işçisi çiftleri doğrulanır. Üyelik tüketicisi tek başına silme yapmaz. Ortak kuyrukta beklenmedik bir silme isteği gelirse kişisel veri içermeyen kalıcı hata ile `skymail.core.dlq` kuyruğuna gider. Anahtarın açılması bu teslimi otomatik olarak geri getirmez.
- **Geçiş** öncesinde iki hizmetin tüketicileri ve yanıt yayıncıları doğrulanır. Ardından core olay üretmeye başlar. Tüketim açık, yayım kapalıysa yanıtlar tabloda bekler. Geri dönüşte önce core üretimi durur. Açık istekler, hata kuyrukları ve bekleyen yanıtlar kontrol edildikten sonra tüketim kapatılır. Bekleyen yanıt varken tabloyu kaldıran geri göç başarısız olur.
- **Yedekten dönüşte** `erasure-replay` alt komutu standart girdiden her satırda bir JSON nesnesi okur. `request_id` ve `subject_id` zorunludur. `emails` hiç bulunmaz veya boş dizidir. Akış doğrudan borudan gelir. Girdi bir terminalse veya türü belirlenemiyorsa komut ayarları okumadan durur. Komut aynı silme işini yürütür ve makbuzu saklar. Olay yayımlamaz. Başarıda standart çıktıya satır numarası, durum ve sayaçları, hatada standart hataya yalnız satır numarası ve hata sınıfını yazar. Tamamlanmamış iş veya hatalı girdi varsa çıkış kodu 1, kullanım veya yapılandırma hatasında 2 olur.

### Hesap erişim kapısı

`/v1` token'ı yerelde doğruladığı için (realm'in anahtarları) Keycloak'ın kapattığı hesap, elindeki access token süresi dolana dek (en çok 300 sn) geçerdi. Silinmekte olan hesap için SkyMail kendi kaydını tutar (`internal/accessgate`, göç `20261205100000_account_blocks`): core'un `core.account.erasure_started` olayı (`skymail.core`, olayın işleminde) ya da core'un Erasure komutu (core "siliyorum" dedikten sonra, ilk silmeden önce), hangisi önce gelirse. Satır kişinin `sub`'ının SHA-256'sını, kaynağını ve zamanını tutar (core'un hesap erişim işareti gibi özet: silmeden sonra `sub`'ın kendisi SkyMail'de kalmaz); silme geri alınmaz ve Keycloak bir `sub`'ı yeniden vermez, satırın sonu yok.

- **Denetim:** `/v1` grubunda token'dan hemen sonra, her istekte birincil anahtarla tek okuma (en çok 1 sn). Erişim kaydı veritabanında olduğu için yeni altyapı yok; çoklu görevde de tutarlı.
- **`ACCOUNT_ACCESS_GATE_MODE`:** `enforce` (varsayılan) engellenene 401 (reddedilen token'la aynı yanıt, `WWW-Authenticate: Bearer error="invalid_token"`), kayıt okunamazsa 503 `server.access_gate_unavailable` (`Retry-After: 1`); `log` okur ve sayar, kimseyi durdurmaz; `off` okumaz. Kayıt her kipte yazılır.
- **Günlük ve metrik:** ret ve okunamama satırı `account_access_gate` (istek kimliği, karar, kip; kişi yok); `skymail_account_access_gate_total{mode,decision="allowed|blocked|unavailable"}`, seriler 0'dan.
- **Girişi kapatılan hesap:** core Keycloak'ta kapatılan ve yeniden açılan hesap için `core.account.disabled` / `core.account.enabled` yayımlar (Microsoft Entra'nın sürekli erişim değerlendirmesi kalıbı). SkyMail olayı ipucu sayar, core'a sorar (`POST /v1/members/resolve`): hesap kapalıysa engeller (`reason = 'disabled'`), açıksa bu engeli kaldırır; silme engeli kalıcıdır ve kapalı hesap engelini ezer. Sıra önemsiz; core'un saatlik turu kaçan değişikliği yeniden yayımlar. core yalnız kaydettiği kişi için `core.account.enabled` yayımlar: kapatılıp bütün gruplardan çıkan, sonra açılan kişi geri döndüğünde `core.member.joined` / `core.yk.joined` da core'a sorulur ve engel kalkar (kayıt yalnız özet tuttuğu için SkyMail kendi başına soramaz). Göç `20261205110000_account_blocks_disabled`.
- **Kapsam dışı:** oturum kapanışı (arayüzde arka kanal çıkışıyla düşer, skymail-frontend) ve Keycloak'ın geçici kilidi (hesap açık kalır).

### Okuyucu

SPEC §6.1–6.3, ADR-0100 karar 5–6; `internal/reader`, `internal/graph`.

- **Okuma:** dakikada bir, kutu geneli `GET /users/info@/messages`, `$filter=receivedDateTime ge <işaret − 15 dk>`, `$orderby=receivedDateTime asc`, sayfa başına 50, `Prefer: IdType="ImmutableId"`. Klasör sorgusu, delta ve `$search` yok. Gece (Türkiye saatiyle 03:00'ten sonra ilk yoklama) son 7 gün yeniden okunur: pencerenin kaçırdığı ileti dizine girer, dizindeki hiçbir ileti yeniden sınıflanmaz. Sayfada önce Gönderilmiş Öğeler işlenir: kutunun kendine gönderdiği iletinin dönen kopyası, Bcc'sini bilen gönderilmiş kopyadan sonra dizine girer. Danışma kilidi (`skymail-backend reader`) ile aynı anda tek görev okur.
- **Açılış:** `info@`'nun geçmişi dizine girmez. `on`'un ilk yoklaması açılıştır (`reader_state.opened_at`, saniyeye yuvarlı; yeniden başlatmada değişmez). `on` açılıştan önce gelen hiçbir iletiyi okumaz: ilk yoklama, 15 dk geri okuma ve gece taraması açılışın gerisine inmez; Graph yine de listelerse ileti sayılıp geçilir (`before_opening`). `dry-run` dizine yazmadığı için açılış yazmaz; ilk yoklamada son 7 günü okur (sınıflama gerçek postayla görülsün diye).
- **Tekilleştirme:** dizindeki değişmez kimlik bir daha okunmaz (yalnız Gereksiz klasörüne girip çıkması izlenir). Aynı `internetMessageId`, yön ve gönderenle gelen ikinci öğe `duplicate_of` ile tutulur, kimse görmez. Gönderilmiş kopya ile kutuya geri teslim edilen kopya ayrı öğelerdir (yönleri farklı), aynı konuşmadadır.
- **Gövde:** yalnız yeni ileti için ayrıca okunur (`Prefer: outlook.body-content-type="text"`; HTML gelirse burada düz metne çevrilir), en çok 100 KB düz metin aramaya saklanır. HTML gövde ve ekler açılınca Graph'tan (bilet 14).
- **Taslaklar** (taslak ya da Taslaklar klasöründe) ve **Giden Kutusu** okunmaz (gönderilmiş kopya Gönderilmiş Öğeler'e gelince okunur). **Gereksiz:** SCL ≥ 5 ya da Gereksiz klasörü. Silinmiş Öğeler'e taşınan ileti dizinde kalır.
- **Hata ve yeniden deneme:** 429, 502, 503, 504 ve bağlantı hatası `Retry-After` kadar (yoksa 1, 2, 4 sn) beklenip en çok 4 kez denenir; 2 dakikadan uzun `Retry-After` beklenmez, sonraki yoklama dener. 401'de token bir kez yenilenir. İşaret her sayfadan sonra ilerler; yarıda kalan yoklama kaldığı yerden sürer. Hata `reader_state.last_error`'a Graph durumu ve hata koduyla yazılır.
- **Takılmama:** veritabanının veri yüzünden reddettiği ileti (SQLSTATE 22, 23) sayılıp geçilir (`unindexable`), okuyucuyu durdurmaz; `info@`'da kalır. Metindeki NUL ve geçersiz UTF-8 temizlenir.
- **Kişisel veri:** okuyucunun günlüğü ve `last_error` adres, konu ya da ad taşımaz: sayılar, Graph'ın durum kodu ve hata kodu, veritabanı SQLSTATE'i.

#### Sınıflama (SPEC §6.2, sırayla)

İletinin **geldiği andaki** (`receivedDateTime`) adres sahibi kullanılır, bugünkü değil: `address_periods` her adresin hangi aralıkta kimin `active` adresi olduğunu tutar (onaylanınca ya da bırakılmış adres yeniden verilince açılır, bırakılınca kapanır; dönemi olan adres silinemez). Bekleyen, karantinadaki ya da önceki sahibin dönemine düşen posta, adres sonradan kime verilirse verilsin yerinden oynamaz.

Kulüp alan adındaki adresler karşılaştırılırken yerel kısım ilk `+`'dan kesilir (artı adresleme: `kagan.kivanc+x@` → `kagan.kivanc@`, `info+x@` → `info@`); dizinde saklanan adres değişmez.

1. SkyMail'in gönderdiği ileti (Gönderilmiş Öğeler'deki ileti ve gönderim UUID'si, `sends`): gönderenin görünümü; `from = info@` ise ekip. Gelen iletideki UUID'ye bakılmaz.
2. Gönderilmiş Öğeler'deki ileti, `from` o an etkin kulüp adresi: sahibi (`from`). Gönderilmiş kopyadan alıcılara bir şey düşmez; kutuya gelen kopya onlarındır.
3. Gelen iletide To/Cc'de o an etkin kulüp adresi: her sahip (`to`, `cc`). Kutunun kendi gönderdiği iletinin kutuya dönen kopyasında, gönderilmiş kopyanın Bcc'sindeki adresler de (`bcc`): Exchange teslim edilen kopyada Bcc'yi hiçbir başlıkta bırakmaz (D3), gönderilmiş kopya bırakır. Kimseye düşmeyen ve `info@` alıcı değilken kutunun kendi gönderisi dönmüşse (`from` o an etkin kulüp adresi ya da `info@`): gönderenin görünümü (`from`; `info@` ise ekip, `info`), gönderilmiş kopyası gibi. Graph iki kopyayı her sırada listeleyebilir; gönderilmiş kopyadan önce dizine giren dönen kopya Bcc'yi bilmez, kişinin iletisi bu yüzden ekibe düşmez.
4. Yanıt zinciri (`In-Reply-To`, sonra `References`): bilinen iletiyi gören görünümler; kişi yalnız o an bir adresi varsa (`thread`).
5. To/Cc'de o an kimsenin olmayan ama daha önce birinin olmuş adres: ekip, "bırakılmış adres" ipucu.
6. To/Cc'de `info@` ya da Outlook'tan `info@` olarak gönderilmiş: ekip (`info`).
7. Hiçbiri: ekip (`unowned`); P2-Type Bcc ise "Bcc ile geldi" ipucu.

3 ve 4'te `info@` da alıcıysa ileti ekipte de görünür. Konuşma bizim tablomuzda (`threads`): iletinin kendi öbür kopyası, sonra yanıtladığı bilinen ileti; Exchange `conversationId` kullanılmaz (D2).

**Kim neyi görür:** `access (message_id, view, via)`; `view` `person:<sub>` ya da `team`. Satırı olmayan görünüm iletiyi görmez, konuşmada da (bilet 14 uçları bu tabloyla süzer). Başlıklar bir iletiyi başkasının görünümüne açamaz: sahte `Message-ID` ikinci kopya sayılır ya da kendi iletisi olur, sahte `References` yalnız gönderenin kendi iletisini konuşmaya katar.

#### Tablolar

`address_periods`, `sends` (gönderim UUID'si, gönderen, `from`; bilet 15: durum, hata, taslak kimliği, `Idempotency-Key` ve istek özeti, alıcı/ek sayısı, boyut, gönderim ve denetim zamanı, bulunan gönderilmiş kopya; bilet 40: dış alıcı sayısı), `send_requests` (kişinin son dakikadaki gönderim istekleri), `send_attempts` (son 5 dakikada Graph'a giden denemeler ve taslak yüklemeleri: gönderen, zaman, bayt, ileti mi), `drafts` (taslağın sahibi ya da ekibin, türü, yanıtladığı ileti, alıcılar, konu, boyut, revizyon, son gönderimi, son düzenleyen), `signatures`, `threads`, `messages` (değişmez kimlik, `internetMessageId`, yön, konuşma, tarih, konu, gönderen, alıcılar, Bcc yalnız gönderilmiş kopyada, ön izleme, düz metin, ekli, önem, junk, SCL, ipucu, sınıf, gönderim UUID'si (yalnız gönderilmiş kopyada), `In-Reply-To`, `References`), `access`, `reader_state` (kip başına açılış (yalnız `on`), işaret, son yoklama, son hata, son gece uzlaştırması).

#### Metrikler

`skymail_reader_polls_total{result=ok|failed|skipped}`, `skymail_reader_messages_total{result=indexed|duplicate|known|draft|outbox|before_opening|gone|body_too_large|junk_changed|unindexable|would_index}`, `skymail_reader_classified_total{class=person|team|person_team}`, `skymail_reader_hints_total{hint=bcc|released_address}`, `skymail_reader_reconciliations_total`, `skymail_reader_lag_seconds` (son dizine alınan en yeni iletinin gelişinden dizine girişine), `skymail_reader_last_success_timestamp_seconds`; hepsi `mode` etiketiyle.

### Benim postalarım: okuma uçları

SPEC §6.4–6.6, bilet 14; `internal/mail`, `internal/mailhtml`, `internal/imageproxy`, `internal/handlers/mail.go`.

**Kim:** `/v1/me/...` posta uçlarını çağıranın **etkin** (`active`) kulüp adresi açar; her istekte bakılır, rol değil (kulüp e-postası kararı). Adres bırakılınca hemen 403 `mail.no_active_address` (token beklenmez). Rolsüz token'ın kimlik denetiminden geçmesi bilet 35'te. DK (`skymail:read`) `/v1/people/{sub}/...` ile etkin adresi olan ya da olmuş herkesin görünümünü okur; YK dahil başka kimse başkasının görünümünü okuyamaz. DK başkasının görünümünü yalnız okur: `/v1/people` altında her yazma isteği 403. "Benim postalarım" çağıranın kendisinindir: adresi olan DK üyesi kendi postasında durumları herkes gibi değiştirir. Hiçbir GET durum değiştirmez; açmak okundu yapmaz.

**Gizlilik:**
- Her ileti kendi `access` satırıyla süzülür; `thread_id` görünürlük vermez. Sahte `References` ya da ikinci kopya (`duplicate_of`) başkasının iletisini konuşmaya katsa da o ileti listede, konuşmada, sayıda ve aramada yoktur.
- Konuşmanın satırı (son ileti, zamanı, sayılar) görünümün gördüğü iletilerden hesaplanır; `threads.last_message_at` gösterilmez.
- Görülmeyen ileti, konuşma, ek ve durum isteği 404 `mail.not_found`: başkasının iletisi olmayan iletiden ayırt edilmez. Toplu değişiklikte biri görülmüyorsa hiçbiri değişmez.
- Bcc listesi yalnız gönderene, kendi görünümünde gösterilir (DK'ya ve Bcc alıcısına gösterilmez); aramaya da girmez. `via` ("neden görüyorum") yalnız görünümün sahibine.
- Gönderilmiş: görünümün gönderdiği (Gönderilmiş Öğeler'deki kopya, `via` `sent` ya da `from`). Kutuya dönen ve From'u kişinin adresi olan kopya (`via=from`, gelen) "Gelen"dedir: From taklit edilebilir.

**Görünümler** (bir konuşma, gördüğü iletilerden biri o görünümdeyse görünür): Gelen = alınan, arşivlenmemiş, gereksiz ve çöp değil; Yıldızlı; Gönderilmiş; Arşiv; Gereksiz (SCL ≥ 5 ya da Gereksiz klasörü); Çöp; Taslaklar bilet 17'de. Çöpteki konuşma satırı yalnız çöpteki iletileri sayar, öbürleri çöptekileri saymaz.

**Durum:** `message_states (message_id, view, read_at, starred_at, archived_at, trashed_at, hidden_at)`, görünüm başına (ekip görünümü bilet 18'de aynı tabloyu kullanır); `access` satırına bağlı, o gidince gider. `info@`'daki Exchange durumu değişmez. "Çöpü boşalt" `hidden_at` yazar: ileti o görünümde bir daha görünmez, geri alınamaz; `info@`'dan ve öbür görünümlerden silinmez. DK, kişinin çöpü boşaltarak gizlediği iletiyi o kişinin çöpünde `hidden: true` işaretiyle görmeye devam eder (denetim; açışı denetim kaydına yazılır).

**Arama:** `messages.search` (üretilmiş `tsvector`, GIN): konu (A), gönderen ve Kime/Bilgi adları ve adresleri (B; adres parçalarıyla), düz metin gövde (C); `simple` sözlük, Türkçe harfler katlanır (`skymail_fold`: ç→c, ğ→g, ı/I/İ→i, ö→o, ş→s, ü→u). Sorgu `websearch_to_tsquery` (sözcükler, "öbek", OR, -sözcük). Varsayılan: gereksiz ve çöp dışındaki her görünüm; `view` ile tek görünüm.

**Gövde süzgeci** (`internal/mailhtml`, SPEC §6.6): izin listesi (öğe, öznitelik, stil özelliği); betik, olay özniteliği, form, çerçeve, SVG/MathML içerikleriyle atılır. Bağlantı yalnız `http`, `https`, `mailto` ve SkyMail'in kendi sitesi (`mail.`, `sandbox-mail.`) dışı; ana makine adı karşılaştırmadan önce DNS'in okuduğu biçime çevrilir (IDNA/UTS 46: tam genişlikli harf ve nokta, yumuşak tire, sondaki nokta; okunamayan ad atılır) ve bağlantı o biçimle yazılır; `target=_blank rel="noopener noreferrer nofollow"`. Göreli ve aynı site adresleri, `srcset`, `background`, CSS `url()` (kodlanmışı dahil: ters bölü ve izinli olmayan işlev geçmez) atılır. `cid:` görseli ekin yoluna (`…/attachments/{aid}?inline=1`) çevrilir; uzak görselin `src`'si yoktur, `data-skymail-remote-src` vekil yolunu taşır (ön yüz "Görselleri göster"de `src`'ye koyar; varsayılan kapalı). Kulüp alan adındaki görseller hiç alınmaz. HTML'deki bütün yollar `/v1/` ile başlar: ön yüzün sunucusu kendi önekine çevirir.

**Ekler:** içerik türü Graph'ınki yalnız izin listesindeyse (PNG, JPEG, GIF, WebP, PDF), yoksa `application/octet-stream`; `X-Content-Type-Options: nosniff`; `Cache-Control: no-store`; `inline=1` yalnız görselde (PNG, JPEG, GIF, WebP), PDF ve öbürü `Content-Disposition: attachment` (PDF ön izlenmez, yalnız indirilir); her yanıtta `Content-Security-Policy: sandbox`. Dosya adından biçim karakterleri (Unicode Cf: yön denetimleri U+200E, U+200F, U+202A–U+202E, U+2066–U+2069, sıfır genişlikliler, yumuşak tire) ve denetim karakterleri atılır. Liste `$select=id,name,contentType,size,isInline` ile içeriksiz okunur; gövde `cid:` andığında satır içi ekler tek tek okunup `contentId` eşlenir (en çok 20).

**Uzak görsel vekili** (`internal/imageproxy`; bilet 23'ün 03.12 kararı): yalnız iletinin kendi gövdesindeki adresler (istemci adres veremez). Kulüp alan adı (her yazımıyla) ilk istekte ve her yönlendirmede reddedilir. Bağlanılan adres bağlanırken denetlenir: yalnız genel internet (loopback, özel, link-local, site-local, CGNAT, çok noktaya yayın, belgeleme, NAT64, 6to4 ve rölesi, IPv4 uyumlu/çevrilmiş IPv6, IETF ayrılmış … değil), port 80/443, vekil yok, çerez ve referrer yok, en çok 3 yönlendirme, 10 sn. Yanıt baytlarıyla PNG, JPEG, GIF ya da WebP olmalı (SVG değil), en çok 5 MB. Gövdedeki adresler 15 dk bellekte tutulur.

**DK denetim kaydı:** DK'nın her konuşma, ileti, ek ve uzak görsel açışı, içerik verilmeden önce `audit_log`'a: `mail.thread_opened`, `mail.message_opened`, `mail.attachment_opened`, `mail.remote_image_opened`; `target` `message:<id>` ya da `thread:<id>`, ayrıntıda görünüm (ve ek kimliği ya da görsel numarası). Listesi ve araması da (Microsoft Purview'daki SearchQueryInitiated kalıbı): `mail.threads_listed` (görünüm, klasör, sayfa, süzgeçler) ve `mail.searched` (görünüm, arama metni `q`, klasör, süzgeçler), `target` görünüm. `actor_sub` DK. Yazılamazsa içerik verilmez. Kişinin kendi okuması ve araması yazılmaz. Bu satırlar YK'ya ve DK'ya `GET /v1/audit/mail-access` ile görünür (SPEC §4; ön yüzde "Denetim kaydı"); denetim kaydının öbür satırları orada gösterilmez.

**Graph:** gövde ve ekler her açışta Graph'tan (`SKYMAIL_GRAPH`); ileti `info@`'da yoksa dizindeki düz metin `body_unavailable: true` ile döner; Graph cevap vermezse 503 (`Retry-After: 5`). `SKYMAIL_GRAPH=graph`, okuyucu kapalı ve sertifika yokken gövde ve ekler 503.

### Gönderme (yeni posta)

SPEC §7.1, ADR-0100 karar 7, bilet 15; `internal/send`, `internal/graph/send.go`, `internal/handlers/send.go`. `info@` adına ve ekip gönderimi bilet 18, yanıt/ilet 16, taslak 17.

- **Kimden:** yalnız çağıranın kendi **etkin** kulüp adresi, olduğu gibi (`from`; başka adres, `info@` ya da işlev adı, artı etiketi, görünen adlı biçim 403 `mail.from_not_allowed`). Adres `send`'den hemen önce yeniden denetlenir: taslak yazılırken bırakıldıysa hiçbir şey gitmez, taslak silinir (403 `mail.no_active_address`). Görünen ad çağıranın token'daki `name`'i; `@` (tam genişlikli ve küçük biçimleri dahil), `<`, `>`, `"` ya da kodlanmış sözcük (`=?`) içeriyorsa konmaz. Reply-To, Sender ya da başka başlık alınmaz: bilinmeyen alan 400 `mail.bad_message`. Adresi olan DK üyesi kendi adresinden gönderir; başkası adına hiç (`/v1/people` altında yazma 403).
- **Graph:** JSON taslak (`POST /users/info@/messages`, `from` açıkça, gönderim UUID'si genişletilmiş özellikte) → ekler (3 MB'tan küçüğü tek istekte, 3 MB ve üstü upload session, parçalar 3,2 MB; upload adresi yalnız Graph/Exchange'inse, token gitmez) → `send`. MIME yok. POST'lar yalnız 429'da yeniden denenir: 5xx ya da kopan bağlantıdan sonra yeniden göndermek çift taslak ya da çift posta olur.
- **Başlık enjeksiyonu:** konu, alıcı adları ve adresleri satır sonu ve denetim karakteri (C0, DEL, C1, U+2028/2029) taşıyamaz (400); adres çıplak `ad@alan` olmalı (görünen ad, grup, köşeli ayraç yok), yerel kısım ≤ 64, toplam ≤ 254.
- **Gövde:** HTML okuma bölmesinin izin listesinden geçer (`mailhtml`, `Outgoing`: betik, olay, form, çerçeve yok; bağlantı http/https/mailto, SkyMail'in kendi sitesine değil; görsel yalnız uzak http/https, `cid:`/`data:`/göreli atılır). Düz metin de olur. En çok 1 MB.
- **Ekler:** en çok 25 ek; ekler ve gövde birlikte 25 MB (413 `mail.too_large`). Program ve betik gönderilmez (400 `mail.attachment_blocked`): uzantı Gmail'in ve Exchange Online Protection'ın varsayılan ortak ek süzgecinin birleşimi (`exe`, `js`, `ps1`, `lnk`, `iso`, `docm` …; son uzantı, büyük/küçük harf fark etmez), içerik PE/ELF/Mach-O ile başlıyorsa adı ne olursa olsun. Arşiv açılmaz; giden her postayı EOP zararlı yazılım için tarar (SkyMail'de ClamAV yok). Dosya adından yol, biçim (yön denetimleri) ve denetim karakterleri atılır, `:` `_` olur (NTFS akış adı: `rapor.pdf:x.exe` → `rapor.pdf_x.exe`, uzantısıyla reddedilir); içerik türü yalnız ortam türü olarak okunabiliyorsa alınır (parametresiz; `multipart/*` ve `message/*` alınmaz), yoksa uzantıdan. Upload parçasında yönlendirme izlenmez. Taslak JSON'unda HTML kaçışlanmaz (`<` olduğu gibi: Graph'ın 4 MB isteğine karşı).
- **Sınırlar** (kişi başına, ayar): dakikada 10 gönderim isteği (yeni gönderim, aynı anahtarla tekrar ya da yeniden deneme: alınan her istek `send_requests`'e yazılır, kişinin bir dakikadan eski satırları bir sonraki isteğinde silinir; hâlâ gönderilmekte olanın tekrarı sayılmaz), herhangi 24 saatte 300 alıcı (Exchange'in alıcı oranı sınırı gibi kayan pencere; başarısız gönderim sayılmaz), iletide 100 alıcı (To+Cc+Bcc, tekilleştirilmiş; 400 `mail.too_many_recipients`), herhangi 5 dakikada Graph'a giden 50 MB gövde ve ek (başarısız deneme de sayılır: Graph yüklemeyi sayar; bayt hesabı aşağıda), **aynı anda bir gönderim** (biri sürerken başka ileti 429 `concurrent_sends`; aynı anahtar sürerken yine 409 `mail.send_in_progress`). `concurrent_sends`'in `Retry-After`'ı: öbür gönderimi bu görev sunuyorsa 5 sn; yalnız kayıt `sending` ise (görev durdu ya da başka görev gönderiyor) kaydın son denemesinden 11 dk sonrasına, yani kaydın `unknown` olacağı ana kalan süre (yukarı yuvarlanır, en az 1 sn). Takılı kayıt kişiyi en çok bu kadar tutar; istemci boşuna 5 sn'de bir denemez. Reddedilen istek hiçbir sayaca yazılmaz (işlem geri alınır). Aşınca 429 `mail.rate_limited`, Türkçe ileti, `params.limit` (`messages_per_minute`, `recipients_per_day`, `bytes_per_5_minutes`, `concurrent_sends`), `params.max` (bayt sınırında MB) ve ne zaman sığacağını söyleyen `Retry-After`.
- **Kutunun sınırları** (bilet 40, ayar): kutu ortak, sınırı da (SPEC §7.1, D5). Herkesin gönderimi birlikte: dakikada 25 ileti (Exchange kutu başına 30; Outlook'tan info@ gönderimine pay), 5 dakikada Graph'a giden 120 MB (Graph kutu başına 150 MB; aşağıda), herhangi 24 saatte 8 000 alıcı (Exchange'in kutu başına alıcı oranı sınırı 10 000, kulüp içi alıcılar dahil; kalan 2 000 Outlook'tan info@ gönderimine ve paya; SkyNotify kendi kutularından gönderir, bu sınıra girmez), herhangi 24 saatte 800 dış alıcı (kiracının TERRL'i 10 000, SkyNotify'ın bütçesi 9 000; aşılırsa kiracının hiçbir kutusu 24 saat dışarı gönderemez). İki günlük sınır ayrı: 8 000 info@ kutusunun kendi alıcı sayısı (iç + dış), 800 kiracının ortak dış alıcı bütçesinden SkyMail'in payı (SkyNotify 9 000 + SkyMail 800 = 9 800 < 10 000; 200 Outlook'tan info@ dış gönderimine). Dış alıcı `yildizskylab.com` dışındaki adrestir: `info@` ve kulüp adresleri sayılmaz. Aşınca 429 `mail.mailbox_rate_limited` "Kulüp kutusunun gönderim sınırı doldu: …", `params.limit` (`messages_per_minute`, `bytes_per_5_minutes`, `recipients_per_day`, `external_recipients_per_day`), `params.max`, `Retry-After`. Her deneme (`send_attempts`: kim, ne zaman, Graph'a giden bayt; 5 dakika tutulur) kutu dakikasına ve baytlara, `sends.recipients` ve `sends.external_recipients` kutunun gününe sayılır (başarısız gönderim sayılmaz).
- **Bayt hesabı:** Graph'ın 150 MB'ı Graph'a giden istek gövdesini sayar, dosyanın ham boyutunu değil. 3 MB altı ek tek isteğin JSON'unda base64 gider (her 3 bayt 4 bayt: `4·⌈n/3⌉`), 3 MB ve üstü upload session'la olduğu gibi (`n`). Gönderimin baytı gövde + konu + eklerin bu boyutudur (`Prepared.Outgoing`); kişinin ve kutunun 5 dakikası ve `send_attempts.bytes` bunu sayar. Kayıttaki `size_bytes` ve 25 MB ileti sınırı ham boyuttur. En büyük ileti (25 MB, hepsi 3 MB altı eklerde) Graph'a en çok ~33,3 MB gider: MB ayarları en az 34 (tek ileti her zaman sığar). En çok 140: Graph'ın 150 MB'ının altında 10 MB pay, sayılmayanlar için (JSON'un alan adları ve alıcıları, istek başlıkları, Outlook'tan info@ gönderimi). Varsayılan 120 MB giden boyutla 150'nin altında kalır. Bütün sınırlar tek kutu kilidi altında sayılır: aynı anda gelen istekler (bir kişinin ya da birkaçının) sınırı aşamaz.
- **Bellek:** istek gövdesi okunmadan önce rotaya göre sınırlanır (fasthttp `HeaderReceived`): yalnız `POST /v1/me/messages`, yanıt/ilet uçları ve taslak eki 32 MB, taslak JSON'u 8 MB, öbür her istek 1 MB; fazlası okunmadan 413. Multipart gövde sunucuda önceden ayrıştırılmaz (bir kez, gönderim işleyicisinde okunur). fasthttp gövdeyi (32 MB'a kadar) işleyiciden önce belleğe okur (`StreamRequestBody` kapalı): kişinin ikinci isteğinin gövdesi de bellekte olur. Kişi başına tek gönderim, ileti ayrıştırılmadan önce bu görevde tutulur: ikinci istek yalnız multipart ayrıştırması, ekin kopyası ve Graph'a giden kopyalar olmadan yanıtlanır.
- **Çift gönderim yok:** `Idempotency-Key` zorunlu (ileti başına yeni, ör. UUID; kişiye göre). Aynı anahtar ve aynı istek ilk gönderimin sonucunu döner (`Idempotent-Replayed: true`), Graph'a yeniden gitmez; başka bir iletiyle 422 `mail.idempotency_key_reused`; ilk gönderim sürerken 409 `mail.send_in_progress` (`Retry-After`). `failed` kayıt, hata geçici ise (Graph 429/408/5xx, zaman aşımı, ağ, token, veritabanı) aynı istek ve aynı anahtarla yeniden denenir: aynı kayıt ve UUID, son denemeden en az 30 sn sonra, toplam en çok 3 deneme; erken gelen istek `Retry-After` ile yanıtlanır. Kalıcı hata (Graph'ın başka 4xx'i, `ErrorSendAsDenied`, adres bırakıldı) yalnız yeniden yanıtlanır, Graph'a gitmez (`Retry-After` yok; yeni ileti yeni anahtar ister). Kayıtta `attempts`, `retryable`. Kayıt Graph'a gitmeden yazılır.
- **Sonuç:** 202 ve kayıt. `sent`: Graph aldı. `unknown`: `send` net yanıt almadı (5xx, zaman aşımı); gitmiş olabilir, yeniden gönderilmez, okuyucu gönderilmiş kopyayı bulursa kapatır. `failed`: Graph bir adımı reddetti, hiçbir şey gitmedi, taslak silinir (502 `mail.send_failed`, 429'da 503 `mail.graph_busy`). Graph `ErrorSendAsDenied` → 409 `mail.send_as_denied` "Adresin Exchange'te henüz yok." (adres burada etkin ama takma ad Exchange'te değil). Sonuç kendi süresiyle (30 sn) kaydedilir, Graph'ın 10 dakikasından kalanla değil: süresi dolan gönderim de `unknown`/`failed` olarak yazılır. Yarıda kesilen (görev durdu) `sending` kayıt, son denemesinden 11 dk sonra kişinin bir sonraki gönderiminde `unknown` olur.
- **Gönderim sonrası denetim:** okuyucu Gönderilmiş Öğeler'deki kopyayı UUID ile bulur (UUID yalnız gönderilmiş kopyada okunur; gelen iletideki UUID hiçbir şey açmaz ve kayda dokunmaz), `from`'unu istenenle karşılaştırır: `confirmed` ya da `from_mismatch` (alarm: `send_from_mismatch` hata satırı, yalnız gönderim UUID'si; `skymail_reader_send_checks_total{result="from_mismatch"}`). İlk bulunan kopya karar verir. Ön yüz kalıcı uyarıyı `GET /v1/me/sends?state=from_mismatch` ile gösterir.
- **İçerik yok:** `sends` ve günlük konu, gövde, alıcı adresi ya da dosya adı tutmaz: durum, sayılar, boyut, `from`, Graph durum ve hata kodu, taslak kimliği.
- **Metrik:** `skymail_send_total{result=sent|unknown|failed|send_as_denied|address_not_active|rate_limited|mailbox_rate_limited|replayed|retried}`. Kutunun sınırları, `limit` etiketiyle (`messages_per_minute`, `bytes_per_5_minutes`, `recipients_per_day`, `external_recipients_per_day`): `skymail_send_mailbox_used` (penceredeki kullanım; bayt bayt olarak), `skymail_send_mailbox_limit`, `skymail_send_mailbox_usage_ratio` (okunurken veritabanından), `skymail_send_mailbox_limited_total` (sınırın tuttuğu gönderim), `skymail_send_mailbox_near_limit_total` (kullanım %80'e varınca bir kez; ayrıca `send_mailbox_near_limit` uyarı satırı, sınır dolunca `send_mailbox_limited`). Satırlar içerik taşımaz: sınırın adı ve sayılar.
- **Dağıtım listesi:** tek adres, çok alıcı; dış alıcı sayımı onu tek sayar. Kiracının bir dağıtım listesine gönderim gerçekte nasıl sayılıyor, açılışta ölçülür (bilet 26 listesi).

### Yanıt, tümünü yanıtla, ilet

SPEC §7.1, bilet 16; `internal/send/response.go`, `internal/graph/send.go`, `internal/handlers/send.go`.

- **Uçlar:** `POST /v1/me/messages/{id}/reply`, `…/reply-all`, `…/forward` (JSON ya da multipart: `message` + `attachments`, yeni posta gibi) ve `GET /v1/me/messages/{id}/compose?mode=reply|reply-all|forward` (varsayılanlar: Kimden, Kime, Bilgi, konu; ilette taşınacak ekler; hiçbir şey yazmaz). Ekip karşılıkları `/v1/team/messages/{id}/…` (bilet 18; aşağıda).
- **Yalnız görülen ileti:** ileti çağıranın kendi `access` satırıyla açılır (bilet 14 süzgeci); başkasınınki ya da olmayan 404 `mail.not_found`, Graph'a hiç gidilmez. DK `/v1/people` altında yanıtlamaz (403).
- **Graph:** `createReply` / `createReplyAll` / `createForward`, `from` her çağrıda açıkça (D2: yazılmazsa `info@`); In-Reply-To ve References Exchange'in (yanıt konuşmaya katılır). Graph'ın yanıtından yalnız taslağın `id`'si akışla okunur; `id`'den önce kopan yanıtta taslak Taslaklar'da kalır (log `send_draft_orphaned`, `skymail_send_draft_left_total`; hangisi olduğu bilinemediği için silinmez). Sonra taslak SkyMail'in dediğine ayarlanır (PATCH: alıcılar, boş liste dahil; konu; gövde; önem; gönderim UUID'si) → ekler → `send`. Graph'ın taslağa koyduğu her ek (iletinin ekleri, yanıtın satır içi görselleri; ek listesinin bütün sayfaları) kaldırılır: yalnız kişinin ekleri gider. `send`'den hemen önce ekler yeniden listelenir; kişinin ve taşınanların sayısından fazlası varsa gönderilmez (`failed` / `unexpected_attachment`, taslak silinir).
- **Varsayılanlar** (istekte olmayan alan): Kimden kişinin etkin adresi; yanıt asıl iletinin göndereni (Reply-To varsa o; Reply-To kişinin kendisi ya da `info@` ise From; From kişinin kendisiyse gittiği kişiler), tümünü yanıtla ek olarak Kime ve Bilgi; kişinin kendi adresi ve `info@` çıkarılır (artı etiketiyle de), öbür kulüp adresleri kalır; ilette alıcı yok (400 `mail.no_recipients`); konu "RE: …" / "FW: …" (zaten varsa eklenmez). Verilen liste olduğu gibi kullanılır (`"cc": []` Bilgi'siz).
- **Alıntı:** kişinin metninin altına asıl ileti. Başlık satırlarını SkyMail asıl iletinin kendi alanlarından yazar (Kimden, Gönderildi, Kime, Bilgi, Konu; Türkiye saati); Exchange'in taslaktaki alıntısı kullanılmaz, çünkü kişinin kendi gönderdiği iletide Bcc satırı taşıyabilir. Asıl gövde info@'dan okunur, giden gövdenin izin listesinden geçer (betik, olay, form, çerçeve yok; `cid:`/`data:` görseller atılır, asıl iletinin satır içi görselleri taşınmaz). `quote: false` alıntısız. 2 MB'ı aşan alıntı konmaz, bir satır söyler. Alıntı iletinin boyutuna, kişinin ve kutunun bayt sınırlarına sayılır.
- **İlet ekleri:** asıl iletinin ekleri Graph'ın kopyasıyla gitmez; `original_attachments` (yoksa satır içi görseller dışındakilerin hepsi) info@'dan yeniden okunup yeni ek kurallarıyla denetlenir ve yeniden yüklenir: adla (istek kaydedilmeden 400 `mail.attachment_blocked` / `mail.bad_attachment`, `params.attachment_id`) ve içerikle (okununca; kayıt `failed`, taslak silinir), kişinin ekleriyle birlikte 25 MB ve 25 ek.
- **Gerisi yeni postanın:** `Idempotency-Key` (istek özeti yanıtlanan iletiyi, türü, alıntıyı ve taşınan ekleri de kapsar), kişi ve kutu sınırları, tek gönderim, `send`'den önce adres denetimi, okuyucunun `from` denetimi, yanıtlar ve hatalar. Asıl ileti artık info@'da yoksa 409 `mail.original_gone`.

### Taslak ve imza

SPEC §7.2–7.3, bilet 17; `internal/send/drafts.go`, `internal/signature`, `internal/handlers/drafts.go`, `internal/handlers/signature.go`.

- **Taslak** info@'nun Taslaklar'ında durur (Graph yazar, `from` açıkça kişinin etkin adresi; ekler, büyükleri de, doğrudan taslağa); sahibi ve listesi `drafts` tablosunda (okuyucu taslak okumaz; `/v1/me/threads?view=drafts` boş kalır, liste `GET /v1/me/drafts`). Kişinin taslağı yalnız onun: başkasınınki ve olmayan 404 `mail.draft_not_found`; DK kişinin taslağını görmez.
- **Uçlar:** `POST /v1/me/drafts` (yeni; `answers` ile görülen bir iletiye yanıt/tümüne/ilet: Graph `createReply…`, Graph'ın koyduğu ekler kaldırılır, bilet 16'nın varsayılanları, alıntı gövdenin sonunda süzülmüş, ilette asıl ekler yeniden okunup denetlenir; 201), `GET /v1/me/drafts` (liste, en son kaydedilen önce), `GET /v1/me/drafts/{id}` (gövde ve ekler info@'dan; gövde giden gövdenin izin listesinden geçer), `PATCH /v1/me/drafts/{id}` (kaydet: olmayan alan kalır, gövde verilmezse ya da son yazılanla aynıysa (SHA-256 `body_hash`) yeniden yazılmaz ve sayılmaz, hiçbir şey değişmediyse Graph'a gidilmez; taslak gövdesi alıntı payıyla en çok ~3 MB; `revision` verilirse taslağınki olmalı, değilse 409 `mail.draft_changed`; bir kişinin taslak değişiklikleri sırayla, öncekini en çok 10 sn bekler), `POST /v1/me/drafts/{id}/attachments` (multipart `attachments`, yeni ek kuralları, 25 MB/25 ek), `DELETE /v1/me/drafts/{id}/attachments/{aid}`, `POST /v1/me/drafts/{id}/send` (`Idempotency-Key`), `DELETE /v1/me/drafts/{id}` (info@'dan gerçekten siler; 204; silmeden önce Graph'ta hâlâ taslak mı okunur, değilse yalnız kaydı unutulur, ileti silinmez). Kişi başına en çok 200 taslak (409 `mail.too_many_drafts`).
- **Gönderim:** yeni posta gibi: kayıt, sınırlar, tek gönderim, `from` yine yalnız etkin adres, en az bir alıcı; Kimden, alıcılar, konu ve önem listedeki kopyadan değil info@'daki taslaktan okunup yeniden denetlenir; istek özeti taslağı ve revizyonunu adlandırır (taslak değiştikten sonra aynı anahtar 422). Kayıt alınır alınmaz, Graph'a gitmeden `drafts.send_id` yazılır (gönderilirken de taslak sayılmaz: değiştirilmez, silinmez); `drafts.send_id` `sends`'e `ON DELETE RESTRICT` bağlıdır. Gönderim UUID'si gönderimde taslağa yazılır, adres `send`'den hemen önce yeniden denetlenir. Başarısız gönderim taslağı silmez (listede kalır, `last_send_id`); gitmiş olabilecek taslak artık taslak değildir: listelenmez, değiştirilmez, silinmez (info@'da gönderilmiş kopyadır); aynı anahtar gönderimi yeniden yanıtlar.
- **Ekip taslakları** (bilet 41, SPEC §7.3, §8): `drafts.team`, sahipsiz; bütün YK (`skymail:manage`) görür, kaydeder, ek koyar, gönderir, siler. Kimden varsayılan `info@` (görünen ad yok), ya da yapanın kendi etkin adresi; yanıt taslağında iletinin geldiği adres (çağıranınkine geldiyse o). Kimden taslak yapılırken belli olur (kayıtta değişmez, 400); başka üyenin adresinden yapılmış taslağı öbürleri kaydeder ama yalnız sahibi gönderir (403 `mail.from_not_allowed`). Kayıtta ve gönderimde `revision` zorunlu (gönderimde `?revision=`; 400 `mail.revision_required`), silmede isteğe bağlı; eski revizyon 409 `mail.draft_changed`. Bir taslağın değişiklikleri (kayıt, ek, gönderim, silme) bütün görevlerde sırayla: veritabanında oturum kilidi (`pg_try_advisory_lock`, en çok 10 sn, sonra 409 `mail.draft_busy`). Taslak gönderimin olarak yalnız gönderilen revizyondaysa ve gitmiş olabilecek başka gönderimi yoksa işaretlenir (yoksa gönderim başarısız, hiçbir şey gitmez, 409); kayıt da yalnız böyle bir gönderim yokken yazılır. Gönderimde info@'daki Kimden taslağınkiyle aynı olmalı (değişmiş ya da boşsa 409). 200 sınırı sayımla ekleme aynı kilitli işlemde. `drafts.updated_by` son düzenleyen (yaptı, kaydetti, ek koydu ya da kaldırdı), API'de `updated_by`. Yüklenen bayt kaydedenin ve kutunun 5 dakikalık sınırına sayılır; gönderim gönderenin sınırlarından, `info@` adına gönderim denetim kaydına (`mail.team_sent`: tür, yanıtlanan ileti, `draft_id`; içerik ve alıcı yok). Silme denetim kaydına (`mail.team_draft_deleted`). DK salt okur: Bcc boş döner, her liste (`mail.drafts_listed`) ve açış (`mail.draft_opened`) sunulmadan önce denetim kaydına. Ekip en çok 200 taslak.
- **Yükleme sayımı:** taslağın kaydedilen gövdesi ve eklenen ekleri de kişinin ve kutunun 5 dakikalık bayt sınırına sayılır (`send_attempts.message = false`; kutunun dakikalık ileti sayımına girmez); gönderimde yeniden sayılmaz.
- **İmza:** `GET/PUT /v1/me/signature` (etkin adresle), `GET/PUT /v1/team/signature` (PUT `skymail:manage`, GET ayrıca DK). Sınırlı HTML sunucuda süzülür: kalın, italik, altı çizili, bağlantı (http/https/mailto), satır; başka öğe, öznitelik ya da görsel yok (metni kalır); en çok 10 000 karakter (400 `signature.too_long`); `""` kaldırır. Yazma penceresi Kimden'e göre ekler.

### Yeni posta bildirimi (bilet 19)

SPEC §9. Kod: `internal/mailnotify` (tercih, iş), `internal/mail/unread.go` (sayılar), gönderim `internal/notices` (bilet 35'in kuyruğu ve işçisi; ikinci bir gönderim yolu yok).

- **Tercih:** `GET/PUT /v1/me/notification-preference`, gövde `{"mode": "daily" | "instant" | "off"}`; etkin adresi olan herkes, rol gerekmez (Benim postalarım gibi `Own`). Satırı olmayan `daily`'dir; `updated_at` yalnız kişi seçince. Başka değer `400 notification_preference.bad_request`. `instant`'a geçiş ve `off`'tan geri dönüş o andan sonra gelen postayı bildirir. `off` aynı işlemde kişinin kuyrukta bekleyen posta bildirimlerini bırakır (`preference_off`). Yazma önce etkin adresi `FOR SHARE` kilitler (iş ve hesap silmeyle aynı sıra); adres o arada gittiyse `403 mail.no_active_address`, tercih satırı yazılmaz. Hesap silme tercihi siler (`EraseOwnerTx`).
- **Günlük özet** (`skymail.digest`): her gün İstanbul 08:00'den sonraki ilk tıkta (`job_runs` satırı `mail-digest`), `daily` olan ve etkin adresi olan her kişiye, son bildiriminden beri Gelen kutusuna okunmamış posta geldiyse. Değişkenler: `UnreadCount` (Gelen'deki okunmamış konuşma, `/v1/me/counts` gibi), `NewCount` (son bildirimden beri gelen okunmamış ileti), `Items` (en yeni 5 okunmamış konuşmanın en yeni okunmamış iletisi: `From` (ad, yoksa adres; en çok 100 karakter), `Subject` (en çok 150)), `MailUrl` (`SKYMAIL_APP_URL`). Gövde ve ek taşımaz. `UnreadCount` konuşma sayar ve son bildirimden önce gelip hâlâ okunmamışları da kapsar; `NewCount` ileti sayar ve yalnız son bildirimden sonra gelen okunmamışları: bir konuşmaya üç yanıt gelirse `UnreadCount` 1, `NewCount` 3 olabilir.
- **Anlık** (`skymail.new`): `instant` olana, yeni okunmamış posta gelince; kişiye en çok 10 dakikada bir (`last_instant_at`), arada gelenler sonraki bildirimde toplanır. Değişkenler günlük özetinkiyle aynı. Okunmuş gelen posta bildirim doğurmaz.
- **Ekip özeti** (`skymail.team-digest`): günlük özetle aynı koşuda, info@ / Sahipsiz'in Açık'ında konuşma ya da açık "bırakılsın mı?" sorusu varsa, etkin adresi olan ve core'un YK'da dediği (`addresses.in_yk`) her kişiye (`off` olan hariç). Değişkenler: `OpenCount`, `QuestionCount`, `TeamUrl` (`…/team`), `QuestionsUrl` (`…/addresses`). YK'da olup etkin adresi olmayan almaz: rol sahiplerinin listesi SkyMail'de yok.
- **"Yeni" ne demek:** kişinin görünümüne iletinin girdiği an (`access.created_at`, veritabanı saati) son bildirimin kapsadığı andan (`notification_settings.notified_through`) sonra. Okuyucunun işlemi damgasından biraz sonra görünebileceği için son 2 dakika bir sonraki bakışa bırakılır.
- **Gönderim:** satır `address_notices`'a (`kind` `mail_digest`, `mail_new`, `team_digest`; `address` boş, `variables` dolu) aynı işlemde yazılır; işçi 30 sn'de bir `POST /v1/notifications` ile gönderir: türler isteğe bağlı (kişinin tercihi SkyMail'de), alıcı `allowed_channels: ["email"]`, `source.kind` tür. SkyMail'in kendi anahtarı `skymail:digest:<sub>:<gün>`, `skymail:team-digest:<sub>:<gün>`, `skymail:new:<sub>:<kapsadığı an, µs>` (yalnız SkyMail'de): aynı gün yeniden koşmak ikinci satır yazmaz. SkyNotify'a `Idempotency-Key` ve `source.ref` olarak bildirimin rastgele kimliği gider (`skymail:<wire_key>`): yeniden deneme çift göndermez, SkyNotify'ın süresiz sakladığı anahtar kişiyi anmaz (bilet 20). Kişinin gönderilmemiş aynı türden eski bildirimi yenisi gelince bırakılır (`superseded`); posta bildirimi 12 saatte gitmezse bırakılır. Gönderilen ya da bırakılan satırın değişkenleri silinir; satır 30 gün sonra süpürülür. KC'de `skymail-service`'e `skynotify:access` gelene kadar SkyNotify 403 verir, satırlar bekler.
- **Kişinin kilidi:** iş her kişiyi kendi işleminde yeniden okur: etkin adresi `FOR SHARE` (hesap silme ve bırakma bekler; adres gitmişse hiçbir şey yazılmaz, tercih satırı yeniden yaratılmaz) ve tercih satırını kilitleyip (`RETURNING mode`) seçim değiştiyse kuyruğa yazmaz. Postayı da aynı işlemin bağlantısından okur (havuzdan ikinci bağlantı almaz).
- **Tek görev:** iş dakikada bir tıklar, danışma kilidiyle (`skymail-backend mail notices`) bir görev çalışır. `SKYNOTIFY_URL` yoksa iş başlamaz (tercih uçları çalışır). Günlük satırı (`mail_notices`) yalnız sayılar: kuyruğa giren anlık, özet ve ekip özeti; kişi, gönderen, konu yok.
- **Bayrak** `SKYMAIL_MAIL_NOTICES`: `on` (varsayılan) ya da `off`: açılışta kuyrukta bekleyen bütün posta bildirimleri tek `UPDATE` ile bırakılır (`notices_off`; adres bildirimleri etkilenmez), sonra hiçbir şey kuyruğa girmez; tercihler okunur ve yazılır. Geri alma kolu: imaj geri alınacaksa önce bayrak `off` ile deploy (eski imaj posta satırlarını okuyamaz, bırakılmış olanlara dokunmaz), sonra imaj. Bırakma açılışta bir kez koşar: Dokploy eski görevi durdurup yenisini açar, o yüzden yeter; eski görev yenisiyle bir süre birlikte koşacak biçimde deploy edildiyse (eski görev o arada kuyruğa yazabilir) `off`'u iki kez deploy et.
- **Şablonlar** SkyNotify'ın Template seed'inde (skynotify-frontend `emails/skymail-digest.tsx`, `skymail-new.tsx`, `skymail-team-digest.tsx`): isteğe bağlı, kategori `skymail`, yalnız e-posta, system şeridi.

### Kutu boyutu (bilet 20)

SPEC §10, D5: `info@` 100 GB'lık bir UserMailbox, SkyMail hiçbir iletiyi silmez. Kod: `internal/graph/folders.go` (ölçüm), `internal/mailboxsize` (iş, alarm, metrik), göç `20261204170000_mailbox_size`.

- **Graph sözleşmesi:** Graph'ta kutu ya da klasör boyutu alanı yok: `mailFolder`'ın özellikleri `childFolderCount`, `displayName`, `isHidden`, `parentFolderId`, `totalItemCount`, `unreadItemCount` (v1.0 ve beta `$metadata`, 2026-12-04; `sizeInBytes` yok, `$select=sizeInBytes` 400 alır), `mailboxSettings`'te de yok. Raporlar API'sinin kutu kullanımı (`getMailboxUsageDetail`) `Reports.Read.All` ister: `skylab-skymail` kaydında Entra uygulama izni yok (yalnız `info@`'ya kapsamlı Exchange RBAC). Bu yüzden her klasörün MAPI `PidTagMessageSizeExtended`'i (0x0E08, 64 bit; [MS-OXCFOLD] 2.2.2.2.1.10–11: klasördeki iletilerin toplam boyutu, alt klasörler hariç) tek değerli genişletilmiş özellik olarak okunur (Graph'ın "Get single-value property" belgesi, mailFolder: `Mail.Read`): klasör listelerinin kendisinde `$expand=singleValueExtendedProperties($filter=id eq 'Long 0x0E08')` ile; liste bir klasörü özelliksiz dönerse o klasörün kendi `GET /users/info@/mailFolders/{id}?$select=id&$expand=…`'i (belgelenen biçim). Koleksiyonda `$expand` belgelenmediği için Graph listeyi 400 ile reddederse listeler `$expand`'sız yeniden istenir ve her klasörün boyutu kendi GET'inden okunur. Klasörler `GET /users/info@/mailFolders?includeHiddenFolders=true&$top=100&$select=id,childFolderCount&$expand=…` ile listelenir (yalnız üst düzey döner), alt klasörü olan her biri `…/childFolders` ile gezilir, sayfalar `@odata.nextLink`'le. Toplam = **posta klasörlerinin** toplamı (gizliler dahil). Arama klasörleri (`@odata.type` `#microsoft.graph.mailSearchFolder`) sayılmaz: başka klasörlerin iletilerinin görünümüdür, iki kez sayılırdı. Takvim, kişiler ve Kurtarılabilir Öğeler posta klasörü değildir, sayılmaz (Kurtarılabilir Öğeler'in kotası ayrı; takvim ve kişiler Exchange'in `TotalItemSize`'ına girer: açılıştaki `Get-MailboxStatistics` karşılaştırması bu farkı gösterir, info@'da küçüktür). Boyutu dönmeyen klasör sayılır (`unsized_folders`): toplam o zaman alt sınırdır, uyarı satırı `mailbox_size_partial`. Hiçbir klasör boyut dönmezse (klasör yok ya da hepsi boyutsuz) ölçüm yoktur: koşu başarısız (`mailbox_size_failed`, `no_size`), son ölçüm yerinde kalır, sonraki tıkta yeniden denenir. En çok 2000 klasör.
- **İş:** günde bir, İstanbul 06:00'dan sonra ilk fırsatta (`job_runs` satırı `mailbox-size`, danışma kilidiyle tek görev, 15 dakikada bir bakar); Graph cevap vermezse sonraki tıkta yeniden. Son ölçüm `mailbox_size` tablosunda (boyut, kota, klasör sayısı, boyutsuz klasör, son bildirilen bant). Graph istemcisi yoksa koşmaz.
- **Alarm:** yüzde `SKYMAIL_MAILBOX_ALERT_PERCENT`'i (80) geçince her ölçümde hata satırı `mailbox_size_high` (bayt, kota, yüzde, bant; kişi ve adres yok) ve metrik `skymail_mailbox_size_ratio` ≥ `skymail_mailbox_size_alert_ratio` (alarm kuralı). YK'ya posta bant başına bir kez: eşik, sonra her 5 puan (80, 85, 90 …); aynı bantta kalırken ya da bir bant inince yeniden gönderilmez, eşiğin altına inip yeniden çıkınca gönderilir.
- **YK'ya posta:** bilet 35/19'un kuyruğu (`address_notices`, tür `mailbox_size`, işçi ve yeniden deneme aynı; yeni gönderim yolu yok), alıcı: etkin adresi olan, core'un YK dediği (`in_yk`), silinmekte olmayan herkes (ekip özetinin alıcıları), kişinin yeni posta bildirimi tercihinden bağımsız. `Idempotency-Key` `skymail:mailbox-size:<sub>:<bant>:<gün>`; gönderilmemiş eskisi yenisiyle bırakılır. SkyNotify Bildirimi `skymail.mailbox-size`, yalnız e-posta, değişkenler `UsedGb` (ör. "81.0"), `QuotaGb`, `Percent`, `AlertPercent`, `TeamUrl` (`SKYMAIL_APP_URL` + `/team`). Şablon SkyNotify'ın Template seed'inde (skynotify-frontend; henüz yok: o gelene dek SkyNotify türü tanımaz, bildirim 72 saat yeniden denenir, sonra bırakılır; alarm satırı ve metrik yine çalışır).
- **Metrik** (`/v1/metrics`, son ölçüm veritabanından, her görev aynı sayıyı verir): `skymail_mailbox_size_bytes`, `skymail_mailbox_quota_bytes`, `skymail_mailbox_size_ratio`, `skymail_mailbox_size_alert_ratio`, `skymail_mailbox_size_unsized_folders`, `skymail_mailbox_size_measured_timestamp_seconds`, `skymail_mailbox_size_runs_total{result="ok|failed"}`.
- Dolmaya yaklaşınca ne yapılacağı (çevrimiçi arşiv, eski eklerin dışa alınması) ayrı karar (SPEC §10).

### Ekip kutusu: info@ / Sahipsiz

SPEC §6.4, §8, bilet 18; `internal/handlers/team.go`, `internal/handlers/team_send.go`, `internal/mail/assign.go`, göç `20261204050000_team`.

- **Kim:** bütün YK (`skymail:manage`) okur, durum değiştirir, atar, `info@` adına gönderir; adresi ya da `skymail:use`'u olmasa da. DK (`skymail:read`) görünümleri, iletileri, ekleri ve aramayı salt okur: her liste, arama ve açış denetim kaydına (`mail.threads_listed`, `mail.searched`, `mail.thread_opened`, `mail.message_opened`, `mail.attachment_opened`, `mail.remote_image_opened`; `view: team`); bütün yazma uçları 403. YK'nın ekip okuması kayda yazılmaz. `skymail:use` tek başına ekip kutusunu açmaz.
- **Görünümler:** `open` (info@'ya gelen ya da sahipsiz; atanmamış, arşivlenmemiş, gereksiz ya da çöpte değil), `assigned` (birine verilmiş; arşivde ya da çöpte değil), `starred`, `sent` (ekibin gördüğü her gönderilmiş öğe: `info@` adına), `drafts` (boş), `archive`, `junk`, `trash`. Süzgeç `source=info` (info@'ya gelen, onun adına giden, konuşmasındaki yanıt) ya da `unowned` (Bcc, bırakılmış adres, adressiz). İletide `hint`: `bcc`, `released_address`, `info` (alıcılarda `info@` var); `assigned_to` (adres, zaman). Ekipte `via` gösterilmez; Bcc listesini yalnız iletiyi SkyMail'den gönderen YK üyesi görür (ekip görünümünde de).
- **Durum ekip için tektir** (Outlook paylaşılan kutusu, Front ekip kutusu): biri okuyunca herkes için okunmuş; `message_states.updated_by` son değiştireni tutar. Exchange'teki `isRead`/bayrak değişmez. Çöpe atma (`mail.team_trashed`, ileti başına) ve çöpü boşaltma (`mail.team_trash_emptied`, ileti listesiyle) denetim kaydına. Boşaltılan çöpü DK `hidden: true` ile görmeye devam eder.
- **Atama:** `POST /v1/team/messages/{id}/assign` `{"addresses": [...]}` (1–20, büyük/küçük harf fark etmez): her biri **etkin** kulüp adresi olmalı (yoksa 409 `mail.assignee_not_active`, hiçbiri atanmaz). Sahibine `access via=assigned` (zaten görüyorsa satırı değişmez), `assignments` satırı; ileti kişinin "Benim postalarım"ına düşer (çöpe atmış ya da boşaltmışsa yeniden görünür), ekip "Atanan: X" görür ve ileti `open`'dan `assigned`'a geçer. Aynı kişiye yeniden atama bir şey değiştirmez; devralınmış ya da halefe atamayla gelmiş satır ise normal atamaya çevrilir (sayılır, kayda yazılır; halef ataması geri alınınca gitmez). **Atanmış iletiye gelen ve ekibin gördüğü yanıt atamayı devralır** (Front, Help Scout gibi): okuyucu, yanıtladığı iletinin geçerli atamalarını yeniye yazar (aynı adres dönemi, halef ataması ve kaynak ileti `origin_message_id`, `inherited`; denetimde `inherited: true`). Kişinin kendi yan konuşması (kendi adresinden info@'suz yanıt, dışarıdan yalnız ona gelen) atanana akmaz; halef ataması ayrıca yanıt ayrılanın, bugün kimsenin (ayrılan dahil) bekleyen ya da etkin adresi olmayan bir adresine geldiyse de devralınır. Okuyucu devralmadan önce ana iletinin atama satırlarını kilitler (`FOR KEY SHARE`): eşzamanlı geri alma devralınan satırı görür, atananın erişimi de `via=assigned` olur; konuşma "Atanan"da kalır. Konuşma kuralı (SPEC §6.2 adım 4) kişiye yalnız atamayla gelen erişimi saymaz: yanıt atanana yalnız geçerli atama varken, atama yoluyla düşer. Böylece `unassign` (kaynağı aynı ileti olan devralınmış atamalarıyla birlikte) ve halef geri alma sonraki yanıtları da keser. **Atama, verildiği adres dönemine (`address_periods.id`) bağlıdır** ve yalnız o dönem açıkken sayılır: adres bırakılınca ileti `open`'a döner, `assigned_to`'da görünmez, kişinin kendi görünümünde de atamayla gelen erişim açmaz; kişi adresi geri alınca (yeni dönem) eski atama kendiliğinden geçerli olmaz (sürpriz erişim yok), yalnız yeni atama. `…/unassign` atamayı ve yalnız atamayla gelen erişimi (ve o kişinin durumunu) kaldırır. Her ikisi `mail.assigned` / `mail.unassigned` (hedef `message:<id>`, ayrıntı `assignee_sub`).
- **Halefe:** `POST /v1/team/reassign` `{"from_sub", "to_sub"}`: ayrılanın görünümündeki her ileti (boşalttığı çöp hariç) halefin etkin adresine, kimliği olan tek bir halef atamasıyla (`reassignments`) atanır; yanıt `{"id", "assigned"}`. Ayrılanın `pending` ya da `active` adresi varsa 409 `mail.person_still_active` (postası hâlâ onun; YK başkasının "Benim postalarım"ını böyle açamaz; adres satırları işlem boyunca kilitli), hiç adresi olmamışsa 404 `mail.person_not_found`, halefin etkin adresi yoksa 409 `mail.assignee_not_active`. Ayrılanın görünümü kalır (DK okur). Denetim: `mail.reassigned` (hedef `reassignment:<id>`, ayrılan, halef, ileti listesi). Bu iletiler ekibin olmadığı için `…/unassign` ile değil, `POST /v1/team/reassign/{id}/revoke` ile geri alınır: yalnız o atamanın satırları ve getirdiği erişim gider (`mail.reassignment_revoked`, ileti listesi); yeniden geri alma 404 `mail.reassignment_not_found`.
- **Gönderim:** `POST /v1/team/messages` ve `…/{id}/reply|reply-all|forward`, `GET …/{id}/compose`: bilet 15–16'nın uçları, `from` varsayılan `info@` (yanıt ve ilette: ileti çağıranın kendi etkin adresine de geldiyse o, SPEC §7.1), ya da çağıranın kendi etkin adresi (başkası, artı etiketi, işlev adı 403 `mail.from_not_allowed`). `info@` adına gönderimde kişinin adresi denetlenmez, From'da kişinin adı yazmaz; kişinin kendi sınırlarından ve kutunun sınırlarından (`Reserve`, bilet 40) düşer, `Idempotency-Key`, tek gönderim ve okuyucunun `from` denetimi aynıdır. Her `info@` adına gönderim `Reserve`'ün işleminde denetim kaydına: `mail.team_sent`, hedef `send:<uuid>`, ayrıntı tür ve yanıtlanan ileti; içerik ve alıcı yok. Kişinin kendi adresinden gönderimi onundur, kayda yazılmaz. Kişi "Benim postalarım"ından `info@` adına gönderemez.
- **Hesap silme** (bilet 20): kişinin atamaları ve ayrılan ya da halef olduğu yeniden atamalar silinir (ayrılanın atamaları düz atama olarak kalır); `message_states.updated_by`, `assignments.assigned_by`, `reassignments.assigned_by`/`revoked_by` Silinmiş kullanıcı olur. Ayrıntı "Hesap silme (bilet 20)".

### Sahte Graph

`SKYMAIL_GRAPH=fake` (`internal/graph/fakegraph`): bellek içi `info@` kutusu, Graph'ın HTTP dilini süreç içinde konuşur; gerçek `internal/graph` istemcisi ona karşı çalışır. Liste sorgusu (`$filter`, `$orderby`, `$select`, `$expand`, `$top`, `$skip`), taslak, `sendMail`, `send`, `createReply`/`createReplyAll`/`createForward` (ilet asıl iletinin eklerini, yanıt satır içi görsellerini taslağa koyar, Exchange gibi), taslaktan ek silme, ek (doğrudan en çok 3 MB, 3–150 MB upload session), ileti en çok 25 MB. Testler için: belirli yola hata (`FailNextOn`), gönderimi `from`'a bakmadan kutudan çıkarma (`IgnoreFrom`: gönderim sonrası denetimin yakaladığı durum), gelen iletiye sahte özellik (`Inbound.Properties`). Kiracı denemesinin bulguları: takma ad gönderebilir, başka adres `ErrorSendAsDenied`; `from` yazılmayan yanıt `info@`'dan, yeni `conversationId` ile (D2); kutuya Bcc ile gelen kopyada takma ad yok, yalnız `X-MS-Exchange-Organization-Recipient-P2-Type: Bcc` (D3); gönderim UUID'si yalnız gönderilmiş kopyada. Sandbox'ta takma ad sihirbazı koşmadığı için alan adındaki her adres takma addır. Kutu bellektedir: görev yeniden başlayınca boşalır, dizin kalır.

## Yerel geliştirme

Araçlar: Go 1.27, Docker (yerel PostgreSQL 17 ve veritabanı testleri), `make`. API belgesi için ayrı kurulum gerekmez (`go tool swag`, `go.mod`'daki `tool` satırı); yeni göç dosyası için [golang-migrate CLI](https://github.com/golang-migrate/migrate/tree/master/cmd/migrate).

```bash
cp .env.example .env    # SKYMAIL_GRAPH=fake: gerçek kutuya hiç gidilmez
make db                 # compose.dev.yml: 127.0.0.1:5433'te PostgreSQL
make run                # http://localhost:3000/docs
```

Yerelde Keycloak sandbox realm'i (`e-skylab-sandbox`) kullanılır; `/v1/me` için o realm'den `skymail` istemcisine verilmiş bir token gerekir.

- API belgesi: açıklamayı değiştirince `make docs`; CI `docs/` ile kod farklıysa kırmızı.
- Göç: `make create-migration`, `db/migrations/`'a `YYYYMMDDHHMMSS_ad.up.sql` / `.down.sql`. Göçler ikiliye gömülüdür; `DATABASE_MIGRATIONS_MODE=apply` açılışta uygular, `skymail-backend migrate` yalnız göçleri uygulayıp çıkar ([Göç işi](#göç-işi)).
- Ayar ortamdan okunur; çalışma dizininde `.env` varsa ortamda olmayan değerler ondan gelir (`.env` git'e girmez; örnek `.env.example`).

### Ortam değişkenleri

| Değişken | Zorunlu | Varsayılan | Açıklama |
|---|---|---|---|
| `DATABASE_URL` | evet | | PostgreSQL. Production ve sandbox'ta ortak Postgres konteynerinde `skymail` veritabanı, iki login'li rol; Dokploy'da OpenBao referansı. |
| `DATABASE_MIGRATIONS_MODE` | | `off` | `apply`: gömülü göçler port açılmadan uygulanır (danışma kilidiyle tek süreç; skykit-go `pgmigrate`). Veritabanı sürümü imajın gömülü en yeni göçünden büyük ve temizse (göçlü yayından eski imaja geri dönüş; göçler genişletme–daraltma) hiçbir göç uygulanmadan açılır ve uyarı yazar (`version`, `embedded_version`). Bu toleransı taşımayan (skykit-go `pgmigrate`'ten önceki) bir imaja dönüşte yine önce `off` yazılır. Kirli sürüm ya da imajda olmayan daha küçük sürüm başlatmayı durdurur. Başka değer başlatmayı durdurur. |
| `DATABASE_MIGRATIONS_URL` | | `DATABASE_URL` | Yalnız göç işi (`skymail-backend migrate`) okur: şemanın sahibi rolün adresi. Uygulamanın ortamına girmez; yoksa göç işi `DATABASE_URL`'i kullanır. |
| `KEYCLOAK_REALM_URL` | evet | | Token'ları denetleyen realm, ör. `https://e.yildizskylab.com/realms/e-skylab`. |
| `KEYCLOAK_CLIENT_ID` | | `skymail` | Rollerin durduğu ve `aud`'un adlandırması gereken istemci. |
| `SKYMAIL_GRAPH` | evet | | `fake`: bellek içi sahte Graph (sandbox, e2e, yerel). `graph`: Microsoft Graph ve gerçek `info@`, yalnız production. Varsayılanı yok: production yanlışlıkla sahte Graph'la açılmaz. |
| `APP_PORT` | | `3000` | Dinlenen port. |
| `TRUSTED_PROXY_RANGES` | | özel ve loopback aralıkları | `X-Forwarded-For`'una inanılan vekil aralıkları (virgülle CIDR ya da adres). |
| `SKYMAIL_READER` | | `off` | Okuyucu: `off`, `dry-run` (okur ve sınıflar, yalnız kendi yerini yazar; sayaçlar ne dizine gireceğini söyler) ya da `on`. Başka değer başlatmayı durdurur. |
| `SKYMAIL_SEND_MESSAGES_PER_MINUTE` | | `10` | Kişinin dakikadaki ileti sınırı (1–30). |
| `SKYMAIL_SEND_RECIPIENTS_PER_DAY` | | `300` | Kişinin herhangi 24 saatteki alıcı sınırı (1–10 000, kutunun günlüğünden büyük olamaz). |
| `SKYMAIL_SEND_RECIPIENTS_PER_MESSAGE` | | `100` | İleti başına alıcı (To+Cc+Bcc) sınırı (1–500, kişinin ve kutunun günlüğünden büyük olamaz). |
| `SKYMAIL_SEND_MB_PER_5_MINUTES` | | `50` | Kişinin herhangi 5 dakikada Graph'a giden gövde ve ekleri, MB (3 MB altı ek base64: ×4/3; 34–140, kutununkinden büyük olamaz). |
| `SKYMAIL_SEND_MAILBOX_MESSAGES_PER_MINUTE` | | `25` | Kutudan (herkes birlikte) dakikada ileti (1–30; Exchange kutu başına 30). |
| `SKYMAIL_SEND_MAILBOX_RECIPIENTS_PER_DAY` | | `8000` | Kutudan herhangi 24 saatte alıcı, kulüp içi dahil (1–10 000; Exchange'in kutu başına alıcı oranı sınırı 10 000, Outlook'tan info@ gönderimi de oraya sayılır). Dış alıcı sınırı bundan büyük olamaz. |
| `SKYMAIL_SEND_MAILBOX_EXTERNAL_RECIPIENTS_PER_DAY` | | `800` | Kutudan herhangi 24 saatte `yildizskylab.com` dışı alıcı (1–10 000). Kiracının TERRL'i 10 000 ve SkyNotify'la ortak (`SKYNOTIFY_DAILY_RECIPIENT_BUDGET` 9 000): ikisinin toplamı 10 000'in altında kalmalı. |
| `SKYMAIL_SEND_MAILBOX_MB_PER_5_MINUTES` | | `120` | Kutudan herhangi 5 dakikada Graph'a giden gövde ve ek, MB (3 MB altı ek base64: ×4/3; 34–140; Graph kutu başına 150, sayılmayan JSON ve Outlook için 10 MB pay). |
| `CORE_URL` | adres atamak ve hesap silmek için | | core'un Docker ağındaki adresi: core'un Dokploy Swarm servis adı ve `PORT`'u (varsayılan 8080), `http://<core Swarm servis adı>:8080`. core'a `POST /v1/members/resolve` sorulur (core'un `members:read`'i; core `docs/club-members.md`): atamada sahip Member mı (önbelleksiz), saatlik üyelik denetimi ve DK'nın Kişiler listesindeki adlar (10 dk bellekte, core yanıt vermezse ya da 429/503'te `Retry-After` kadar core'a gidilmez, liste adsız gelir). Yoksa adres atanmaz (503), üyelik denetimi koşmaz, adlar sorulmaz. Hesap silme komutu da kişinin silinmekte olduğunu core'a sorar; yoksa 503. |
| `EVENTS_ENABLED` | | `false` | core'un üyelik olaylarının tüketicisi (`skymail.core`). `true` ya da `false`; başka değer başlatmayı durdurur. Açıkken `RABBITMQ_HOST`, `RABBITMQ_USERNAME`, `RABBITMQ_PASSWORD` ve `CORE_URL` gerekir. |
| `EVENTS_ERASURE_ENABLED` | | `false` | `EVENTS_ENABLED` ile birlikte hesap silme isteklerini işler. Kapalıyken üyelik ve erişim olayları olağan akışını sürdürür. |
| `EVENTS_PUBLISH_ENABLED` | | `false` | Silme yanıtlarını yayımlar. Genel tüketim ile silme tüketiminin ikisi de açık olmalıdır. Exchange işçisinin yayınını değiştirmez. |
| `ACCOUNT_ERASURE_EVENT_TIMEOUT` | | `30s` | Olay veya geri yükleme satırı başına süre. Bir saniyeden uzun ve en çok beş dakikadır. HTTP süresi değişmez. |
| `RABBITMQ_HOST`, `RABBITMQ_PORT`, `RABBITMQ_VHOST`, `RABBITMQ_USERNAME`, `RABBITMQ_PASSWORD` | `EVENTS_ENABLED=true` ise | port `5672`, vhost `skylab` | Ortamın olay ağındaki broker ve SkyMail'in kullanıcısı; dağıtımda OpenBao referansları. Parola URL'ye, günlüğe ya da metriğe yazılmaz. |
| `ACCOUNT_ACCESS_GATE_MODE` | | `enforce` | Hesap erişim kapısı ("Hesap erişim kapısı"): `enforce`, `log` ya da `off`. Başka değer başlatmayı durdurur. |
| `SKYMAIL_PILOT_SUBS` | | | Pilot (hub bilet 26, açılış): virgülle Keycloak öznesi (UUID, en çok 20). Doluyken `/v1` yalnız bu kişilere cevap verir (token ve hesap erişim kapısından sonra, rollere ek olarak); öbürleri `403 pilot.closed` alır (ön yüzün "erişimin yok" sayfası). Boş ya da ayarsız: kapı yok, herkes. Servis hesaplarının uçları (`/v1/account-erasures`, `/v1/exchange-commands`) etkilenmez. Adres yönetimi kutu kullanımı değildir: listede olmayan `skymail:addresses` sahibi (ADMIN, YK) yalnız Adresler'i kullanır: `/v1/me` ona yalnız `skymail:addresses` der, `/v1/me/address` 404 `address.not_assigned` (kendi postası kapalı), adres uçları (`/v1/addresses…`, `GET /v1/members`, `/v1/members/yk`, devir ve geri alma, `GET /v1/team/reassignments`) cevap verir, posta uçlarının hepsi `pilot.closed`. Metrik `skymail_pilot_subjects` (0: kapı yok), `skymail_pilot_refused_total`. Bozuk girdi başlatmayı durdurur (değer anılmaz). |
| `EXCHANGE_ALIAS_MODE` | | `manual` | Takma adların Exchange'e yolu (bilet 10): `manual` (Exchange planı ve YK'nın elle onayı) ya da `auto` (Exchange işçisi). Başka değer başlatmayı durdurur. `auto` `EVENTS_ENABLED=true` ister; anahtar yok (claim check). |
| `SKYMAIL_MEMBERSHIP_CHECK` | | `dry-run` | Saatlik üyelik denetimi: `off`, `dry-run` (sorar, sayar, günlüğe yazar, değiştirmez) ya da `on`. Başka değer başlatmayı durdurur. |
| `SKYMAIL_MEMBERSHIP_MAX_RELEASES` | | | Üyelik denetiminin bir koşuda en çok kaç adres bırakacağı; boşken `max(5, sahiplerin %10'u)`. Yalnız YK'nın bilerek yaptığı toplu temizlikte; sonra kaldırılır. |
| `SKYMAIL_CLUB_EMAIL_SYNC` | | `off` | Kulüp e-postası eşitlemesi (bilet 32): `off` (Keycloak'a gidilmez, çıkış kutusu birikir), `dry-run` (gece listeyi okur, sayar, `PUT ?check=true` ile denetler, yazmaz) ya da `on`. Başka değer başlatmayı durdurur. `off` dışında `KEYCLOAK_INTERNAL_URL` ve `KEYCLOAK_SERVICE_CLIENT_SECRET` ister. |
| `SKYMAIL_CLUB_EMAIL_MAX_CHANGES` | | | Gece uzlaştırmasının bir koşuda en çok kaç kişiyi değiştireceği; boşken `max(5, karşılaştırılanların %10'u)`. Yalnız bilinçli toplu düzeltmede; sonra kaldırılır. |
| `KEYCLOAK_INTERNAL_URL` | `SKYMAIL_CLUB_EMAIL_SYNC` `off` değilken | | Keycloak'ın Docker ağındaki taban adresi (`http://<keycloak Swarm servis adı>:8080`; `/realms` ve `/admin` olmadan). Kulüp e-postası çağrıları ve onların token'ı buraya gider (kenardan geçmez, ADR-0016); `SKYMAIL_CLUB_EMAIL_SYNC` `dry-run` ya da `on` iken zorunlu (yoksa açılmaz). Realm `KEYCLOAK_REALM_URL`'den alınır. Token'lar `iss`'e yine genel adı yazar. |
| `SKYNOTIFY_URL` | | | SkyNotify arka ucunun Docker ağındaki adresi (`http://<skynotify-backend Swarm servis adı>:<port>`). Adres atama/bırakma ve yeni posta bildirimleri buraya (`POST /v1/notifications`). Yoksa bildirimler `address_notices`'ta bekler (adres bildirimi 72, posta bildirimi 12 saati geçince gönderilmez). |
| `SKYMAIL_MAIL_NOTICES` | | `on` | Yeni posta bildirimleri (bilet 19): `on` ya da `off` (açılışta bekleyen posta bildirimleri bırakılır, kuyruğa bir şey girmez). Başka değer başlatmayı durdurur. |
| `SKYMAIL_APP_URL` | | `https://mail.yildizskylab.com` | SkyMail'in genel adresi; bildirimlerdeki bağlantılar. Sandbox'ta `https://sandbox-mail.yildizskylab.com`. |
| `SKYMAIL_MAILBOX_QUOTA_GB` | | `100` | `info@`'nun kotası (GB, 1–1024): kutu boyutu buna göre ölçülür (bilet 20). |
| `SKYMAIL_MAILBOX_ALERT_PERCENT` | | `80` | Kutu boyutu alarmının eşiği (yüzde, 50–99): üstünde her gün hata satırı, YK'ya bant başına posta. |
| `KEYCLOAK_SERVICE_CLIENT_ID` | | `skymail-service` | SkyMail'in servis hesabı (client credentials); token'ı `KEYCLOAK_REALM_URL`'nin token ucundan, süresinden 30 sn önceye dek saklanır. |
| `KEYCLOAK_SERVICE_CLIENT_SECRET` | `CORE_URL`, `SKYNOTIFY_URL` varken ya da `SKYMAIL_CLUB_EMAIL_SYNC` `off` değilken | | Servis hesabının sırrı (Dokploy'da OpenBao referansı). Ortam değişkeni deploy'da gelir: rotator `skymail-service`'in sırrını döndürünce skymail-backend yeniden deploy edilmeli (ADR-0050). Hata iletisi değeri anmaz. |
| `OTEL_SERVICE_NAME` | | `skymail-backend` | Günlük satırlarının `service`'i ve izlerin `service.name`'i. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | | | İzlerin gittiği OpenTelemetry Collector (OTLP/HTTP, ör. `http://otel-collector:4318`). Yoksa hiçbir span süreçten çıkmaz, hiçbir yere bağlanılmaz; günlükteki `trace_id` ve giden `traceparent` yine çalışır. `OTEL_TRACES_EXPORTER=none` uç olsa da kapatır. Öbür `OTEL_EXPORTER_OTLP_*` değişkenleri (başlık, zaman aşımı, TLS) dışa aktarıcınındır. |
| `OTEL_RESOURCE_ATTRIBUTES` | | | Ör. `deployment.environment.name=production`. Okunamayan değer başlatmayı durdurur. |
| `OTEL_TRACES_EXPORTER`, `OTEL_EXPORTER_OTLP_PROTOCOL` | | `otlp`, `http/protobuf` | Dışa aktarıcı yalnız `otlp` ya da `none`, protokol yalnız `http/protobuf` olabilir; başka değer (ör. `grpc`, `console`) başlatmayı durdurur. |
| `OTEL_TRACES_SAMPLER` | | `parentbased_always_on` | OpenTelemetry'nin örnekleyicisi. |
| `GRAPH_TENANT_ID`, `GRAPH_CLIENT_ID`, `GRAPH_CLIENT_KEY`, `GRAPH_CLIENT_CERT` | `SKYMAIL_GRAPH=graph` ve okuyucu açıkken (okuma uçlarının gövde ve ekleri ve gönderim de ister) | | `skylab-skymail` uygulama kaydının sertifikası (SPEC §11): kiracı, uygulama kimliği, özel anahtar (Dokploy'da OpenBao referansı) ve açık sertifika. `internal/msauth` okur; hata iletisi hiçbir değeri anmaz. |

## Test

- `make test` (`go test -p 2 -count=1 ./...`). Veritabanı testleri kendi geçici PostgreSQL konteynerlerini açar (`internal/testpostgres`, `postgres:17-alpine`); Docker yoksa atlanır, CI'da atlanan test kırmızıdır.
- Bütün testler Sahte Graph'a karşı koşar (`internal/graph/fakegraph`): gerçek `info@`'ya hiçbir test gitmez. Uçtan uca testler `cmd/skymail-backend/*_test.go`'da; `TestEveryRouteNeedsARoleOrAnAddress` her rotanın rol ya da etkin adres istediğini denetler.

## CI

- `checks.yml`: `gofmt`, `go vet`, olay sözleşmesi (`asyncapi.json`, core kopyasının sha256'sı), swagger farkı, `go build`, `go test` (PostgreSQL ve RabbitMQ ile; atlanan test kırmızı; Exchange betiği koşucunun `pwsh`'ıyla sahte modül üstünde), iki imajın itilmeden derlenmesi (Exchange işçisinin imajında `exchange.ps1` sahte modülle koşar). İşçinin sözleşmesi `exchange-worker/asyncapi.json` da denetlenir. Zorunlu tek denetim `gate`.
- Kip: main'e PR'da yalnız Markdown (ya da `LICENSE`) değiştiyse işler koşmaz; `full-ci` etiketi her işi koşturur. main'e push, elle koşu (`gh workflow run checks.yml --ref <dal>`) ve main dışına PR'lar tam koşar. Production PR'ı ve push'u, main'de yeşil olmuş aynı ağacı yeniden test etmez.
- `docs/` altındaki her dosya derlemeye girer sayılır: oraya Markdown konmaz (yol süzgecinin denetimi CI'ı kırar).

## Dağıtım

- İmaj: [`ghcr.yml`](.github/workflows/ghcr.yml) e-skylab'ın ortak iş akışını (ADR 0103) çağırır: main push'unda imajı iki platform için bir kez derler (`sandbox`, `sha-<7>`; SBOM ve provenance, Trivy taraması) ve sandbox Dokploy kancasını çağırır. `production`'a push (main'in tek squash commit'i, ADR-0089) → main'de aynı ağacı yeşil test etmiş imaj yeniden derlenmeden `:production` ve `:sha-<7>` olur; ağaç main'de var ama test edilmiş imaj yoksa iş durur, derlemez; yalnız main'in hiç görmediği ağaç (production'a doğrudan düzeltme) derlenir. production'ın Dokploy imaj alanı özete sabittir; dağıtımı yayın sihirbazı yapar. Exchange işçisinin imajı (`ghcr.io/skylab-kulubu/skymail-exchange-worker`) aynı ağaçtan aynı kalıpla derlenir, terfi eder ve aynı sürümü alır; şimdilik yalnız linux/amd64 (Dockerfile PowerShell'in linux-x64 paketini tek SHA-256 ile indirir); sandbox kancası `DOKPLOY_EXCHANGE_WORKER_SANDBOX_DEPLOY_HOOK`.
- Sürüm: yayın sihirbazı production'da koşan özeti doğruladıktan sonra `vX.Y.Z` Release'ini açar; [`surum.yml`](.github/workflows/surum.yml) iki imaja da `vX.Y.Z` (ve `vX.Y`, `vX`, `latest`) ekler, derlemez. PR başlıkları Conventional Commits biçimindedir ([`pr.yml`](.github/workflows/pr.yml)); not ve sürüm bunlardan hesaplanır. [`tarama.yml`](.github/workflows/tarama.yml) `production` ve `latest`'i haftada bir Trivy ile tarar (yalnız rapor).
- Dal modeli: iş main'e PR'la girer, main sandbox'a gider; production'a geçiş main'in ağacının tek squash commit'idir (ADR-0089).
- Paket görünürlüğü **public**: Dokploy GHCR'dan anonim çeker.
- Sandbox kanca sırrı (`DOKPLOY_SANDBOX_DEPLOY_HOOK`) yokken iş akışı imajı iter, dağıtmaz.
- Arka ucun genel alan adı yok: yalnız Docker ağında, ön yüzün sunucusu çağırır. Traefik'te bu servise yönlendirme açılmaz; `/v1/metrics` jetonsuzdur ve yalnız kabın içinden (127.0.0.1) okunur.
- <a id="göç-işi"></a>**Göç işi:** `skymail-backend migrate` aynı imajdan, dağıtımdan önce tek seferlik kapta koşar: gömülü göçleri `DATABASE_MIGRATIONS_URL` (yoksa `DATABASE_URL`) ile uygular ve çıkar. Port açmaz, işçi başlatmaz, başka ayar okumaz; kilit ve bekleme sunucununkiyle aynı (`skymail-backend migrations`, en çok 5 dk), her göç kendi `lock_timeout`'unu taşır; kirli sürüm durdurur. Çıkış 0 (uygulandı ya da yapacak iş yok; eski imajın daha yeni şemadaki koşusu dahil), 1 (göç başarısız), 2 (kullanım ya da ayar). Stdout'un son satırı makinece okunur rapordur: `{"event":"migrations","ok":true,"from":…,"to":…,"latest":…,"applied":[…],"ahead":false,…}`; hatada `"ok":false` ve `"error"`. `from` kilitten önce okunur. Sunucu `DATABASE_MIGRATIONS_MODE=off` ile açılınca şemaya hiç dokunmaz; bu düzende uygulama yalnız okur/yazar rolüyle, göç işi sahip rolüyle koşar (e-skylab ADR-0050 eki). Geçişe dek açılışta `apply` sürer.
- Dokploy ortamı: `DATABASE_MIGRATIONS_MODE=apply`, `SKYMAIL_GRAPH` (sandbox `fake`, production `graph`), `DATABASE_URL` OpenBao referansı (ADR-0049). Sırlar ortamda OpenBao referansıdır; döndürülen sır yeniden deploy'la gelir (ADR-0050).
- Okuyucu: sandbox `SKYMAIL_READER=on` (sahte kutu). Production'da önce `dry-run` (sayaçlarla sınıflamaya bakılır; son 7 günü okur, dizine yazmaz), sonra `on`; ikisi de `GRAPH_*` sertifikasını ister (bilet 09). İşaret kipe göre ayrıdır. `on`'un ilk yoklaması açılıştır, ondan önce gelen posta hiç okunmaz: `on` deneme için açılmaz; açılırsa açılış anı kalır, asıl açılışta `reader_state`'in `on` satırı silinir. Açılış sırası (bilet 26): `dry-run` bir gün → `on` + `SKYMAIL_PILOT_SUBS` (bir yönetici ve bir YK üyesi) → `SKYMAIL_PILOT_SUBS` kaldırılır (bütün YK). Geri dönüş `SKYMAIL_READER=off`.
- `KEYCLOAK_REALM_URL` token'ların `iss`'iyle aynı genel adres olmalı (`https://e.yildizskylab.com/realms/e-skylab`, sandbox `.../realms/e-skylab-sandbox`); token'ları doğrulayan anahtarlar bu adresin `/protocol/openid-connect/certs`'inden okunur.
- Stop grace period 30 sn (kapanış 25 sn'de biter).

## Güvenlik ve kişisel veri ilkeleri

- **İleti silinmez:** SkyMail `info@`'dan hiçbir iletiyi silmez (ADR-0100 karar 9). "Çöpü boşalt" yalnız o görünümden gizler. `info@`'dan gerçekten silinen yalnız taslaklardır (sahibi ya da YK silince, hesap silmede).
- **Ne saklanır:** dizinde başlık alanları (konu, gönderen, alıcılar; Bcc yalnız gönderilmiş kopyada), ön izleme ve aramaya en çok 100 KB düz metin. HTML gövde ve ekler saklanmaz: her açışta Graph'tan, önbelleksiz okunur.
- **Günlük satırı** (platformun iç gözlemlenebilirlik sözleşmesi §2; `internal/logging`, `skykit-go/obs`): stdout'a satır başına bir JSON nesnesi: `time` (UTC, ms), `level` (`debug|info|warn|error`), `msg`, `service` (`OTEL_SERVICE_NAME`), istek ya da olay bağlamında `request_id`, `trace_id`, `span_id`. Her HTTP isteğinin sonunda bir erişim satırı (`msg` `http request`: `method`, rota kalıbı `route`, `status`, `duration_ms`; 5xx `error`); `/healthz`, `/readyz` ve `/v1/metrics` yazılmaz. RabbitMQ tüketicisinin ve kendi `Logf` satırlarımızın olay adı `msg`'dedir (eskiden metin olarak `{"event":…}`); alanları satırın alanlarıdır.
- **İstek kimliği ve iz:** gelen `X-Request-Id` yalnız `^[A-Za-z0-9._-]{1,128}$` ise kabul edilir, değilse yenisi üretilir; yanıtta geri yazılır. Gelen W3C `traceparent` isteğin span'inin atasıdır. Platformun servislerine (core, SkyNotify, Keycloak, arka ucun API'si) giden isteklerde `X-Request-Id` ve `traceparent`; Microsoft'a (giriş, Graph) yalnız `traceparent`; uzak görsel vekili hiçbirini göndermez. `tracestate` ve `baggage` hiçbir yere gitmez. Exchange komutu, yazıldığı isteğin `traceparent`'ını giden kutusunda (`exchange_commands.traceparent`) saklar; işçi komutu bu izin çocuğu olan bir tüketici span'inde işler, sonucu o span'le yayımlar.
- **Günlük ve metrik:** okuyucunun günlüğü, `last_error`, gönderim kaydı (`sends`), bildirim ve eşitleme satırları adres, konu, ad, gövde ya da dosya adı taşımaz: sayılar, durum ve hata kodları. 5xx günlüğü somut yolu değil rota kalıbını yazar. IP adresi günlüğe yazılmaz (yalnız istemcinin türü); `X-Forwarded-For` yalnız güvenilen vekil aralıklarından okunur.
- **Token:** her `/v1` token'ı yerelde doğrulanır (imza, `iss`, `exp`); token saklanmaz. Bu servis çerez kullanmaz; tarayıcı token'ı görmez (BFF sunucuda tutar). Servis hesabı token'ı yalnız bellekte, süresinden 30 sn önceye dek.
- **Görünürlük:** iletiyi yalnız `access` satırı olan görünüm görür; görülmeyen ileti 404, başkasının iletisinden ayırt edilmez. DK'nın her liste, arama ve açışı içerik verilmeden önce denetim kaydına yazılır; yazılamazsa içerik verilmez.
- **İçerik güvenliği:** HTML gövde izin listesiyle süzülür; uzak görseller SkyMail'in vekiliyle, varsayılan kapalı (okurun adresi göndericiye gitmez); ekler `nosniff`, `no-store` ve `Content-Security-Policy: sandbox` ile.
- **Saklama süreleri:** denetim kaydı 3 yıl (SPEC §10); gönderilmiş ya da bırakılmış bildirim satırları 30 gün; gönderilen bildirimin değişkenleri hemen silinir; bırakılan Kulüp adresi 12 ay karantinada.
- **Hesap silme:** core'un komutuyla kişiyi anan her satır Silinmiş kullanıcıya çevrilir ya da silinir; ayrıntı "Hesap silme (bilet 20)".
- **Sırlar:** Graph'a istemci sırrı değil sertifika ile girilir; bütün sırlar Dokploy'da OpenBao referansıdır; hata iletileri değer anmaz.
- **Güvenlik açığı bildirimi:** açığı herkese açık issue olarak yazma; kulübe `info@yildizskylab.com` adresinden e-postayla bildir.

## Katkı

- Her değişiklik main'e PR'la girer; doğrudan push yok. Zorunlu denetim `gate`; kod sahibi `.github/CODEOWNERS`'ta. PR'lar squash ile birleşir.
- Dal adları işe göre: `bilet-<no>-<konu>`, `feat/<konu>`, `fix/<konu>`.
- Commit ve PR başlıkları Conventional Commits önekli, Türkçe ve kısadır; değişikliği düz anlatır (ör. "feat(kutu): günlük boyut ölçümü, %80 dolunca YK'ya posta"). Bilet numarası başlığa yazılmaz; bilet bağlantısı PR gövdesine konur. Kod yorumları İngilizce.
- skynotify-backend'den kopyalanan ya da uyarlanan dosyanın başındaki kaynak commit ve telif satırı korunur; yeni kopyada `THIRD_PARTY_NOTICES.md`'ye eklenir.
- API açıklaması değişince `make docs`; yeni ayar `.env.example`'a ve bu README'nin ortam değişkenleri tablosuna yazılır.

## Ayrıntılı belgeler

- [`docs/swagger.yaml`](docs/swagger.yaml), [`docs/swagger.json`](docs/swagger.json): OpenAPI 3.1 (`make docs` üretir).
- [`examples/docker-compose.yml`](examples/docker-compose.yml): hazır imajla deneme.
- [`.env.example`](.env.example): yerel ayar örneği.
- [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md): skynotify-backend'den gelen dosyalar ve lisansı.
- e-skylab: [CONTEXT.md](https://github.com/skylab-kulubu/e-skylab/blob/main/CONTEXT.md), [ADR'ler](https://github.com/skylab-kulubu/e-skylab/tree/main/docs/adr) (SkyMail: 0100; uygulama izni 0101; hesap silme 0051; hatalar 0010; iç ağ 0016; yayın modeli 0089; ad değişikliği 0091; DK 0077).
- core-backend: [`docs/club-members.md`](https://github.com/skylab-kulubu/core-backend/blob/main/docs/club-members.md) (`POST /v1/members/resolve`), [`docs/account-erasure-command.md`](https://github.com/skylab-kulubu/core-backend/blob/main/docs/account-erasure-command.md) (hesap silme komutu), [`docs/outbox-metrics.md`](https://github.com/skylab-kulubu/core-backend/blob/main/docs/outbox-metrics.md) (`skylab_outbox_*`).
- e-skylab-keycloak: [`docs/sky-club-email-api.md`](https://github.com/skylab-kulubu/e-skylab-keycloak/blob/main/docs/sky-club-email-api.md) (Kulüp e-postası ucu).

## Exchange işçisi (`skymail-exchange-worker`, bilet 10)

Kulüp adreslerini `info@`'ya takma ad olarak ekleyen ve kaldıran ayrı küçük hizmet; komutlar RabbitMQ'dan en az yetkiyle çalışan bu işçiye gider ([ADR 0104](https://github.com/skylab-kulubu/e-skylab/blob/main/docs/adr/0104-skymail-alias-commands-go-to-an-exchange-worker-over-rabbitmq-as-claim-checks-with-least-privilege.md)). Aynı depodan ikinci imaj: `exchange-worker/Dockerfile` → `ghcr.io/skylab-kulubu/skymail-exchange-worker`. Veritabanı ve Graph'a erişmez; Exchange yetkili sertifika yalnız bu süreçte durur. SkyMail'den yalnız canlı bir komutun kaydını okur.

- **Akış:** arka ucun komutunu `skymail.exchange` kuyruğundan okur (prefetch 1, elle ack), komutun kaydını SkyMail'den okur, Exchange Online'da `info@`'ya uygular (yalnız `Set-Mailbox -Identity <info@> -EmailAddresses @{Add|Remove}`; rolde `Get-Mailbox` yok, işçi kutuyu hiç okumaz), sonucu `skymail.events`'e yayımlar (publisher confirms + mandatory, ayrı yayın bağlantısı); komut ancak sonuç onaylanınca ack'lenir. Sözleşme `internal/exchangecmd` (arka uçla ortak) ve `exchange-worker/asyncapi.json`: CloudEvents ikili kip, sonuç kimliği UUIDv5(`ae25264f-78ee-5112-8e2a-792d7b245dfb`, komut kimliği). Hiçbir mesajda adres yok.
- **Claim check (ADR 0104):** komutun verisi yalnız `version` ve `expires_at`; adres, işlem ve sürüm komutun kaydındadır: `GET /v1/exchange-commands/{id}` (`id` = `cloudEvents_id`). İşçi kendi Keycloak istemcisiyle (`skymail-exchange-worker`, client credentials) gider; uç uygulama izniyle korunur (ADR 0101): `azp` = `client_id` = `skymail-exchange-worker`, `resource_access.skymail.roles` ∋ `skymail:exchange`, kişinin token'ı reddedilir. Kayıt yalnız komut canlıyken (`pending` ya da `published`, süresi geçmemiş) döner: `410` (geri alındı, süresi geçti, cevaplandı) → hiçbir şey uygulanmaz, sonuç yok, ack (`outcome="stale"`); `404` (SkyMail tanımıyor) → sonuçsuz DLQ (`unknown_command`). Kayıt komutun kendisi değilse (başka işlem ya da sürüm) `rejected`, adres kulüp adresi değilse `invalid_alias`. API'nin `401`/`403`/`429`/`5xx`'i ve erişilemezliği geçicidir (`api_unauthorized`, `api_forbidden`, `api_unavailable`); kayıt bir kez okunur, Exchange'in geçici hatasında yeniden okunmaz.
- **Hatalar:** yalnız adrese ya da komutun kendisine özgü kalıcı hata `failed` sonucudur (`address_in_use`, `primary_address`, `invalid_alias`, `rejected`). Oturum ve yapılandırma hataları (oturum açılamadı, sertifika, kutu bulunamadı, yazma kapsamı dışı, rolde olmayan cmdlet ya da parametre) ve geçici hatalar (SkyMail'in API'si, throttling, ağ, token, bilinmeyen) sonuç değildir: süreç içinde 1 ve 5 sn sonra, sonra kopyası `skymail-exchange.retry`'a (`skymail.exchange.retry.10s|1m|10m|1h`; `skykit-go/events`'in başlık ve sayım kuralı), dördü de geçerse DLQ (`skymail.exchange.dlq`; bekçinin DLQ alarmı). Her geçici deneme `skymail_exchange_attempt_failures_total{class}`'a sayılır. Kimliği okunamayan teslim sonuçsuz DLQ'ya. Süresi geçmiş komut (`expires_at`, oluşturma + 3 saat) uygulanmaz ve cevaplanmaz (410 gibi; `outcome="stale"`).
- **"Zaten var / zaten yok":** işçi okuma yapmadığı için Exchange'in cevabından: var olan takma adı eklemek ya da olmayanı kaldırmak "The command completed successfully but no settings of … have been modified" uyarısı verir (`-WarningVariable` ile yakalanır, metni betikten çıkmaz) → `already: true`. Uyarı yoksa `already: false`; değişiklik yine de idempotenttir. Gerçek kiracıdaki davranışı kurulum sihirbazının `prova`'sı ölçer (`ekle_tekrar`, `kaldir_tekrar`).
- **pwsh köprüsü:** uzun ömürlü `pwsh -NoLogo -NoProfile -NonInteractive -File /app/exchange.ps1`; JSON satırları stdin/stdout. İlk satır oturumun: sertifika ve anahtar (PEM), uygulama, kiracı, kutu; argv ve çocuğun ortamında sır yok (çocuğa yalnız `PATH`, `HOME`, yerel ayar, `POWERSHELL_*`, `DOTNET_*` geçer). Bağlantı `Connect-ExchangeOnline -Certificate … -CommandName Set-Mailbox`. İşlem 90 sn'yi aşarsa ya da pwsh ölürse süreç öldürülür, sonraki işlem yenisini açar (geçici hata). Exchange'in hata metni betikten çıkmaz: sınıfa indirgenir; pwsh'nin stderr'i ve JSON olmayan çıktısı okunmaz.
- **Günlük:** yalnız komut kimliği, tür, sürüm, sonuç/neden, süre. Adres yok (testler günlüğü tarar); `Claim` ve yapılandırma yazdırıldığında da adres ve sır çıkmaz. Satır biçimi arka ucunkiyle aynı (`service` `skymail-exchange-worker`); her komut `process skymail.exchange` span'inde, komutun `traceparent`'ının çocuğu olarak işlenir.
- **Uçlar (iç port, `EXCHANGE_WORKER_PORT`, 3001; yalnız kabın 127.0.0.1'i dinlenir, ağdan erişilmez):** `GET /healthz` (canlılık; RabbitMQ ve Exchange oturumu gövdede, zorunlu değil), `GET /metrics`: `skymail_exchange_commands_total{type,outcome}` (outcome: `done`, `already`, `failed`, `delayed`, `dead_lettered`, `stale`), `skymail_exchange_failures_total{reason}`, `skymail_exchange_attempt_failures_total{class}`, `skymail_exchange_dead_lettered_total{reason}`, `skymail_exchange_retries_total`, `skymail_exchange_command_duration_seconds`, `skymail_exchange_publish_failures_total{target,reason}`, `skymail_exchange_session_up`, `skymail_exchange_certificate_expiry_timestamp_seconds` (`exo`), `skymail_exchange_rabbitmq_connected`, `skymail_exchange_consuming`, `skymail_exchange_publishing_connected|blocked`; Go'nun `go_*` ve sürecin `process_*` aileleri.
- **İmaj:** `mcr.microsoft.com/dotnet/runtime-deps:10.0-noble` (digest'li) + PowerShell 7.6.11 tarball'u (SHA-256) + ExchangeOnlineManagement 3.11.1 nupkg'si (PSGallery SHA-512); kök olmayan kullanıcı (`app`), `HEALTHCHECK` = `skymail-exchange-worker healthcheck`. CI imajı itmeden derler, modülün ve PowerShell'in sürümünü ve `prova`'nın girdi denetimini koşar.

| Değişken | Gerekli | Açıklama |
|---|---|---|
| `EXCHANGE_WORKER_MODE` | evet | `exo` (Exchange Online) ya da `fake` (bellek içi takma ad kümesi; sandbox ve CI). `fake`'te `exchange-fail-<neden>.…@` biçimli adres o kalıcı nedenle düşer (neden tireli yazılır, ör. `exchange-fail-address-in-use.x@`), ekranda hata göstermek için. |
| `EXCHANGE_MAILBOX` | evet | Değiştirilen tek kutu (`info@yildizskylab.com`); komutta yok. Takma adların alan adı da buradan. |
| `RABBITMQ_HOST`, `RABBITMQ_PORT`, `RABBITMQ_VHOST`, `RABBITMQ_USERNAME`, `RABBITMQ_PASSWORD` | host, kullanıcı, parola | İşçinin kullanıcısı (`skymail-exchange`): configure yok, write `skymail.events` ve `skymail-exchange.retry`, read `skymail.exchange`. Port 5672, vhost `skylab` varsayılan. Tüketici ve yayın bağlantısı (`skymail-exchange-worker`, `skymail-exchange-worker-publisher`) `skykit-go/events` ile kurulur. |
| `RABBITMQ_TLS`, `RABBITMQ_CA_CERT_FILE` | hayır | `true` ise iki bağlantı da AMQP over TLS (port 5671, `RABBITMQ_PORT` verilmezse); zincir CA dosyasına (boşsa sistem kökleri), ad `RABBITMQ_HOST`'a karşı doğrulanır. Okunamayan CA dosyası ya da TLS'le 5672 açılışı durdurur. |
| `SKYMAIL_API_URL` | evet | SkyMail arka ucunun Docker ağındaki adresi (`http://<skymail-backend Swarm servis adı>:3000`); komutun kaydı buradan okunur. |
| `KEYCLOAK_REALM_URL` | evet | Realm'in genel adresi (`https://e.yildizskylab.com/realms/e-skylab`, sandbox `…/e-skylab-sandbox`); token ucu `…/protocol/openid-connect/token`. |
| `KEYCLOAK_CLIENT_ID` | hayır | İşçinin istemcisi; boşken `skymail-exchange-worker`. |
| `KEYCLOAK_CLIENT_SECRET` | evet | İstemcinin sırrı (OpenBao referansı). Token yalnız bellekte, süresinden 30 sn önceye dek; pwsh'ye geçmez. |
| `EXO_APP_ID`, `EXO_ORGANIZATION` | `exo`'da | Entra uygulaması `skylab-skymail-exchange`'in kimliği ve kiracının birincil `.onmicrosoft.com` alan adı. |
| `EXO_CLIENT_CERT`, `EXO_CLIENT_KEY` | `exo`'da | Uygulamanın sertifikası ve özel anahtarı (PEM ya da PEM/DER'in base64'ü; PKCS #8 ya da #1). OpenBao referansı; Graph anahtarından ayrı yol. Anahtar sertifikanın değilse işçi başlamaz. |
| `EXCHANGE_WORKER_PORT` | hayır | `/healthz` ve `/metrics` portu (3001). |
| `PWSH_PATH`, `EXCHANGE_SCRIPT` | hayır | İmajın `pwsh`'ı ve betiği; testler için. |
| `OTEL_SERVICE_NAME`, `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_RESOURCE_ATTRIBUTES` | hayır | Arka uçtaki gibi; ad varsayılanı `skymail-exchange-worker`. Uç yoksa hiçbir span süreçten çıkmaz. |

### `prova` (kurulum sihirbazı 09)

İmaj ve gerçek kimliklerle, işçinin yapması gerekeni yapıp fazlasını yapamadığını ölçer:

```bash
cat sertifika.pem anahtar.pem | docker run --rm -i \
  -e EXO_APP_ID -e EXO_ORGANIZATION -e EXCHANGE_MAILBOX -e PROVA_OTHER_MAILBOX \
  ghcr.io/skylab-kulubu/skymail-exchange-worker:sandbox prova
```

- **Girdi:** ortamda `EXO_APP_ID`, `EXO_ORGANIZATION`, `EXCHANGE_MAILBOX` (info@) ve `PROVA_OTHER_MAILBOX` (kiracıda başka bir kutu); stdin'de sertifika ve özel anahtar, PEM blokları, sıra serbest (en çok 64 KiB). Sertifika ve anahtar ortamdan ya da argv'den alınmaz.
- **Adımlar:** `baglanti` (oturum), `kapsam_disi_yazma` (öbür kutuya etkisiz yazma, kendi birincil adresi `SMTP:` ile eklenir: `forbidden` ya da `mailbox_not_found` beklenir), `izinsiz_parametre` (var olmayan rastgele bir kimlikte `-DisplayName`: `parameter_not_found` beklenir; Exchange'e ulaşırsa `parametre_acik`), `takma_ad_ekle` (rastgele `skymail-prova-<10 hex>@<alan adı>`), `ekle_tekrar` (aynısı yeniden: `zaten` ya da `sinyalsiz` GEÇTİ, hata = idempotent değil), `takma_ad_kaldir` (eklendiyse her durumda), `kaldir_tekrar`. Sonra `PROVA idempotent EVET|HAYIR|OLCULEMEDI`.
- **Çıktı (stdout):** adım başına `PROVA <adım> GECTI|KALDI <sınıf>`, ulaşılmayan adım `KALDI atlandi`, girdi hatasında önce `PROVA girdi KALDI eksik_degisken|sertifika`; son satır `PROVA: GEÇTİ` ya da `PROVA: KALDI`. Çıkış kodu 0 yalnız hepsi geçince. Hiçbir satırda adres yok; stderr yalnız eksik değişkenin adını söyler.

## Lisans

MIT — bkz. [LICENSE](LICENSE). skynotify-backend'den kopyalanan ya da uyarlanan dosyalar kendi MIT lisansıyla gelir; liste ve tam metin [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md)'de, her dosyanın başında da kaynak commit ve telif satırı var.
