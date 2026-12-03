# skymail-backend

SkyMail'in arka ucu: YK üyelerinin kulüp adresleri (`ad.soyad@yildizskylab.com`) ve ortak `info@` kutusu, `mail.yildizskylab.com` (sandbox `sandbox-mail.`). Karar: e-skylab ADR-0100. Ön yüz: [skymail-frontend](https://github.com/skylab-kulubu/skymail-frontend).

SkyNotify (bildirim ve toplu posta) ayrı bir üründür; bu servis onun içine girmez. Graph sertifika kodu (`internal/msauth`) skynotify-backend'den kopyadır; dosya başında kaynak commit yazar.

Bu sürümde: sağlık uçları, metrik, API belgesi, Keycloak ile `/v1/me`, adres eşlemesi (kim hangi kulüp adresini kullanıyor) ve `info@`'yu dizine alan okuyucu (sınıflama, konuşma, kim neyi görür). Okuma ve gönderim uçları sıradaki biletlerle gelir.

## Uçlar

| Uç | Ne yapar |
|---|---|
| `GET /healthz` | Canlılık: süreç cevap verdikçe 204. Başka hiçbir şeye sormaz. |
| `GET /readyz` | Hazırlık: görev kapanmıyor ve veritabanı cevap veriyorsa 204, değilse 503. Konteynerin sağlık denetimi (`skymail-backend healthcheck`) bunu sorar. |
| `GET /v1/metrics` | Prometheus metni (`skymail_up`, `skymail_ready`, okuyucunun `skymail_reader_*` sayaçları). Yalnız Docker ağından: dış girişten gelen istek (`X-Forwarded-*`, `Forwarded`, `X-Real-IP` başlığı) 404 alır. |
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

Her `/v1` isteği `Authorization: Bearer <token>` taşır. Token'ı Keycloak'ın userinfo ucu kabul etmeli (canlı ve realm'in), `aud`'u `skymail` istemcisini adlandırmalı (yoksa 401), token'ın `azp`'si `skymail` olmalı (başka istemcinin token'ı 401) ve en az bir SkyMail rolü taşımalı (yoksa 403):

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

`address_periods`, `sends` (bilet 15 genişletir), `threads`, `messages` (değişmez kimlik, `internetMessageId`, yön, konuşma, tarih, konu, gönderen, alıcılar, Bcc yalnız gönderilmiş kopyada, ön izleme, düz metin, ekli, önem, junk, SCL, ipucu, sınıf, gönderim UUID'si (yalnız gönderilmiş kopyada), `In-Reply-To`, `References`), `access`, `reader_state` (kip başına açılış (yalnız `on`), işaret, son yoklama, son hata, son gece uzlaştırması).

#### Metrikler

`skymail_reader_polls_total{result=ok|failed|skipped}`, `skymail_reader_messages_total{result=indexed|duplicate|known|draft|outbox|before_opening|gone|body_too_large|junk_changed|unindexable|would_index}`, `skymail_reader_classified_total{class=person|team|person_team}`, `skymail_reader_hints_total{hint=bcc|released_address}`, `skymail_reader_reconciliations_total`, `skymail_reader_lag_seconds` (son dizine alınan en yeni iletinin gelişinden dizine girişine), `skymail_reader_last_success_timestamp_seconds`; hepsi `mode` etiketiyle.

### Sahte Graph

`SKYMAIL_GRAPH=fake` (`internal/graph/fakegraph`): bellek içi `info@` kutusu, Graph'ın HTTP dilini süreç içinde konuşur; gerçek `internal/graph` istemcisi ona karşı çalışır. Liste sorgusu (`$filter`, `$orderby`, `$select`, `$expand`, `$top`, `$skip`), taslak, `sendMail`, `send`, `createReply`/`createReplyAll`/`createForward`, ek (doğrudan en çok 3 MB, 3–150 MB upload session), ileti en çok 25 MB. Kiracı denemesinin bulguları: takma ad gönderebilir, başka adres `ErrorSendAsDenied`; `from` yazılmayan yanıt `info@`'dan, yeni `conversationId` ile (D2); kutuya Bcc ile gelen kopyada takma ad yok, yalnız `X-MS-Exchange-Organization-Recipient-P2-Type: Bcc` (D3); gönderim UUID'si yalnız gönderilmiş kopyada. Sandbox'ta takma ad sihirbazı koşmadığı için alan adındaki her adres takma addır. Kutu bellektedir: görev yeniden başlayınca boşalır, dizin kalır.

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

| `SKYMAIL_READER` | | `off` | Okuyucu: `off`, `dry-run` (okur ve sınıflar, yalnız kendi yerini yazar; sayaçlar ne dizine gireceğini söyler) ya da `on`. Başka değer başlatmayı durdurur. |
| `GRAPH_TENANT_ID`, `GRAPH_CLIENT_ID`, `GRAPH_CLIENT_KEY`, `GRAPH_CLIENT_CERT` | `SKYMAIL_GRAPH=graph` ve okuyucu açıkken | | `skylab-skymail` uygulama kaydının sertifikası (SPEC §11): kiracı, uygulama kimliği, özel anahtar (Dokploy'da OpenBao referansı) ve açık sertifika. `internal/msauth` okur; hata iletisi hiçbir değeri anmaz. |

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
- Okuyucu: sandbox `SKYMAIL_READER=on` (sahte kutu). Production'da önce `dry-run` (sayaçlarla sınıflamaya bakılır; son 7 günü okur, dizine yazmaz), sonra `on`; ikisi de `GRAPH_*` sertifikasını ister (bilet 09). İşaret kipe göre ayrıdır. `on`'un ilk yoklaması açılıştır, ondan önce gelen posta hiç okunmaz: `on` deneme için açılmaz; açılırsa açılış anı kalır, asıl açılışta `reader_state`'in `on` satırı silinir.
- `KEYCLOAK_REALM_URL` token'ların `iss`'iyle aynı genel adres olmalı (`https://e.yildizskylab.com/realms/e-skylab`, sandbox `.../realms/e-skylab-sandbox`); userinfo bu adrese gider.
- Stop grace period 30 sn (kapanış 25 sn'de biter).
- İlk imaj GHCR'a çıkınca paket görünürlüğü **public** yapılmalı: Dokploy GHCR'dan anonim çeker.
- Kanca sırları (`DOKPLOY_SANDBOX_DEPLOY_HOOK`, `DOKPLOY_DEPLOY_HOOK`) yokken release imajı iter, dağıtmaz ve uyarı basar.

## Lisans

MIT, Yusuf Açmacı (`LICENSE`). skynotify-backend'den kopyalanan ya da uyarlanan dosyalar Enes Genç'in MIT lisansı altındadır; liste ve tam metin `THIRD_PARTY_NOTICES.md`'de, her dosyanın başında da kaynak commit ve telif satırı var.
