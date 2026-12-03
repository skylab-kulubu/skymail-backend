# skymail-backend

SkyMail'in arka ucu: YK üyelerinin kulüp adresleri (`ad.soyad@yildizskylab.com`) ve ortak `info@` kutusu, `mail.yildizskylab.com` (sandbox `sandbox-mail.`). Karar: e-skylab ADR-0100. Ön yüz: [skymail-frontend](https://github.com/skylab-kulubu/skymail-frontend).

SkyNotify (bildirim ve toplu posta) ayrı bir üründür; bu servis onun içine girmez. Graph sertifika kodu (`internal/msauth`) skynotify-backend'den kopyadır; dosya başında kaynak commit yazar.

Bu sürümde: sağlık uçları, metrik, API belgesi, Keycloak ile `/v1/me` ve adres eşlemesi (kim hangi kulüp adresini kullanıyor). Posta işleri sıradaki biletlerle gelir (okuyucu, gönderim).

## Uçlar

| Uç | Ne yapar |
|---|---|
| `GET /healthz` | Canlılık: süreç cevap verdikçe 204. Başka hiçbir şeye sormaz. |
| `GET /readyz` | Hazırlık: görev kapanmıyor ve veritabanı cevap veriyorsa 204, değilse 503. Konteynerin sağlık denetimi (`skymail-backend healthcheck`) bunu sorar. |
| `GET /v1/metrics` | Prometheus metni (`skymail_up`, `skymail_ready`). Yalnız Docker ağından: dış girişten gelen istek (`X-Forwarded-*`, `Forwarded`, `X-Real-IP` başlığı) 404 alır. |
| `GET /v1/me` | Çağıran: Keycloak `sub`, ad ve SkyMail rolleri. |
| `GET /v1/me/address` | Çağıranın `pending` ya da `active` adresi; yoksa 404 `address.not_assigned` ("Adresin henüz atanmadı."). `skymail:use`. |
| `GET /v1/addresses?state=pending,active` | Bütün adresler (durum süzgeci isteğe bağlı), adrese göre sıralı. `skymail:manage` ya da `skymail:read` (DK salt okur). |
| `POST /v1/addresses` | Adres ata: `{"address", "owner_sub"}`. `skymail:manage`. |
| `POST /v1/addresses/suggestions` | Ad ve soyaddan adres önerisi, her biri boş mu: `{"given_name", "family_name", "owner_sub"?}`. Adlar URL'de değil gövdede. `skymail:manage`. |
| `POST /v1/addresses/{address}/confirm-exchange` | `pending` → `active`: takma ad Exchange'te. `skymail:manage`. |
| `POST /v1/addresses/{address}/release` | `active` → `released` (12 ay karantina). `skymail:manage`. |
| `POST /v1/addresses/{address}/request-removal` | `released`/`available` adresin takma adının Exchange'ten kaldırılmasını iste. `skymail:manage`. |
| `POST /v1/addresses/{address}/confirm-removed` | Kaldırma istenmiş adres → `removed`. `skymail:manage`. |
| `DELETE /v1/addresses/{address}` | `pending` atamayı geri al. Yeni adres silinir (karantina yok); `released`/`available`/`removed`'dan yeniden atanmış adres önceki hâline döner, karantina ve kaldırma isteği dahil. `skymail:manage`. |
| `GET /v1/addresses/exchange-plan` | Takma ad sihirbazının girdisi: eklenecek (`pending`) ve kaldırılacak (kaldırması istenmiş) adresler, `generated_at` ile. `skymail:manage` ya da `skymail:read`. |
| `GET /docs`, `GET /docs/openapi.json` | API belgesi (OpenAPI 3.1, `docs/` koddaki açıklamalardan üretilir). |

### Kimlik

Her `/v1` isteği `Authorization: Bearer <token>` taşır. Token'ı Keycloak'ın userinfo ucu kabul etmeli (canlı ve realm'in), `aud`'u `skymail` istemcisini adlandırmalı (yoksa 401) ve en az bir SkyMail rolü taşımalı (yoksa 403):

| Rol | Kim | Ne açar |
|---|---|---|
| `skymail:use` | YK | Benim postalarım |
| `skymail:manage` | bütün YK | info@ / Sahipsiz, adresler |
| `skymail:read` | DK | her şeyi salt okur |

### Adres eşlemesi

Kulüp adresi `ad.soyad@yildizskylab.com`, `info@`'nun Exchange takma adıdır (SPEC §5, ADR-0100 karar 3). Tablo `addresses`; adres küçük harf, harf/rakam/nokta/tire, `@`'ten önce en çok 64, yalnız `yildizskylab.com` (veritabanında da CHECK). Kulübün işlev adları ve kiracıdaki kutular (`info`, `postmaster`, `yk`, `dk`, `bildirim`, `kvkk` …) kişiye verilmez (400 `address.reserved`). Kişi başına en çok bir `pending` ya da `active` adres (benzersiz dizin).

| Durum | Anlamı | Nereden |
|---|---|---|
| `pending` | YK atadı, Exchange'te yok | yeni ya da `removed` adres atanınca; kaldırması istenmiş `released`/`available` adres atanınca |
| `active` | takma ad Exchange'te | `confirm-exchange`; `released`/`available` adres atanınca doğrudan (takma ad Exchange'te duruyor) |
| `released` | kişi YK'dan çıktı ya da YK bıraktı; takma ad Exchange'te kalır, gelen posta sahipsiz, 12 ay (`quarantine_until`) yalnız aynı kişi geri alabilir | `release` |
| `available` | karantina bitti; herkese atanabilir | gece işi (her saat koşar, `EndQuarantines`) |
| `removed` | takma ad Exchange'ten kaldırıldı; posta geri döner. Süren karantina korunur | `request-removal` → sihirbaz → `confirm-removed` |

Karantinadaki adres başkasına 409 `address.quarantined` (`params.quarantine_until`); kullanılan adres 409 `address.taken`; kişinin zaten adresi varsa 409 `address.owner_has_address`; adımın durumu tutmuyorsa 409 `address.wrong_state` (`params.state`).

Her değişiklik aynı işlemde `audit_log`'a yazılır: kim (`actor_sub`; gece işi için boş), ne (`address.assigned`, `address.exchange_confirmed`, `address.released`, `address.removal_requested`, `address.removed`, `address.cancelled`, `address.quarantine_ended`), hangi adres, ayrıntı (sahip, önceki durum, karantina sonu). Saklama 3 yıl (SPEC §10; silme işi ayrı bilet).

YK'da olmayan kişiye atama denetimi ve adresi olmayan YK üyeleri core'dan gelir (bilet 11); gece YK'dan çıkış denetimi bilet 20.

Hatalar `application/problem+json` (RFC 9457, ADR-0010): `type`, `title`, `status`, `detail`, `instance` ve uzantı olarak `code`, `message`, `params`.

## Ortam değişkenleri

| Değişken | Zorunlu | Varsayılan | Açıklama |
|---|---|---|---|
| `DATABASE_URL` | evet | | PostgreSQL. Production ve sandbox'ta ortak Postgres konteynerinde `skymail` veritabanı, iki login'li rol; Dokploy'da OpenBao referansı. |
| `DATABASE_MIGRATIONS_MODE` | | `off` | `apply`: gömülü göçler port açılmadan uygulanır (danışma kilidiyle tek süreç). Başka değer başlatmayı durdurur. |
| `KEYCLOAK_REALM_URL` | evet | | Token'ları denetleyen realm, ör. `https://e.yildizskylab.com/realms/e-skylab`. |
| `KEYCLOAK_CLIENT_ID` | | `skymail` | Rollerin durduğu ve `aud`'un adlandırması gereken istemci. |
| `SKYMAIL_GRAPH` | evet | | `fake`: bellek içi sahte Graph (sandbox, e2e, yerel). `graph`: Microsoft Graph ve gerçek `info@`, yalnız production. Varsayılanı yok: production yanlışlıkla sahte Graph'la açılmaz. |
| `APP_PORT` | | `3000` | Dinlenen port. |
| `TRUSTED_PROXY_RANGES` | | özel ve loopback aralıkları | `X-Forwarded-For`'una inanılan vekil aralıkları (virgülle CIDR ya da adres). |

İskelet `SKYMAIL_GRAPH`'ı yalnız okur ve denetler; sahte Graph ve Graph istemcisi okuyucu biletiyle gelir.

## Yerelde çalıştırma

Go 1.25 ve Docker gerekir.

```bash
cp .env.example .env    # SKYMAIL_GRAPH=fake: gerçek kutuya hiç gidilmez
make db                 # compose.dev.yml: 127.0.0.1:5433'te PostgreSQL
make run                # http://localhost:3000/docs
```

Yerelde Keycloak sandbox realm'i (`e-skylab-sandbox`) kullanılır; `/v1/me` için o realm'den `skymail` istemcisine verilmiş bir token gerekir.

## Geliştirme

- Test: `make test` (`go test -p 2 ./...`). Veritabanı testleri kendi geçici PostgreSQL konteynerlerini açar (`internal/testpostgres`); Docker yoksa atlanır, CI'da atlanan test kırmızıdır.
- API belgesi: açıklamayı değiştirince `make docs`; CI `docs/` ile kod farklıysa kırmızı.
- Göç: `make create-migration`, `db/migrations/`'a `YYYYMMDDHHMMSS_ad.up.sql` / `.down.sql`. Göçler ikiliye gömülüdür.

## CI ve yayın

- `checks.yml`: `gofmt`, `go vet`, swagger farkı, `go build`, `go test` (PostgreSQL ile), imajın itilmeden derlenmesi. Zorunlu tek denetim `gate`. Main'e PR'da yalnız Markdown değiştiyse işler koşmaz; production PR'ı main'de yeşil olmuş aynı ağacı yeniden test etmez.
- `release.yml`: main'e push → `ghcr.io/skylab-kulubu/skymail-backend:latest`, `:sandbox`, `:sha-<7>` ve sandbox Dokploy kancası. `production`'a push (main'in tek squash commit'i, ADR-0089) → main'de test edilmiş aynı ağacın imajı yeniden derlenmeden `:production` olur. Kanca sırları (`DOKPLOY_SANDBOX_DEPLOY_HOOK`, `DOKPLOY_DEPLOY_HOOK`) yoksa adım atlanır.

## Dağıtım (bilet 06 için)

- Arka ucun genel alan adı yok: yalnız Docker ağında, ön yüzün sunucusu çağırır (`http://<uygulama-adı>:3000`). Traefik'te bu servise yönlendirme açılmaz; `/v1/metrics` jetonsuzdur ve yalnız iç ağ korumasına dayanır.
- Dokploy ortamı: `DATABASE_MIGRATIONS_MODE=apply`, `SKYMAIL_GRAPH` (sandbox `fake`, production `graph`), `DATABASE_URL` OpenBao referansı.
- `KEYCLOAK_REALM_URL` token'ların `iss`'iyle aynı genel adres olmalı (`https://e.yildizskylab.com/realms/e-skylab`, sandbox `.../realms/e-skylab-sandbox`); userinfo bu adrese gider.
- Stop grace period 30 sn (kapanış 25 sn'de biter).
- İlk imaj GHCR'a çıkınca paket görünürlüğü **public** yapılmalı: Dokploy GHCR'dan anonim çeker.
- Kanca sırları (`DOKPLOY_SANDBOX_DEPLOY_HOOK`, `DOKPLOY_DEPLOY_HOOK`) yokken release imajı iter, dağıtmaz ve uyarı basar.

## Lisans

MIT, Yusuf Açmacı (`LICENSE`). skynotify-backend'den kopyalanan ya da uyarlanan dosyalar Enes Genç'in MIT lisansı altındadır; liste ve tam metin `THIRD_PARTY_NOTICES.md`'de, her dosyanın başında da kaynak commit ve telif satırı var.
