# skymail-backend

SkyMail'in arka ucu: YK üyelerinin kulüp adresleri (`ad.soyad@yildizskylab.com`) ve ortak `info@` kutusu, `mail.yildizskylab.com` (sandbox `sandbox-mail.`). Karar: e-skylab ADR-0100. Ön yüz: [skymail-frontend](https://github.com/skylab-kulubu/skymail-frontend).

SkyNotify (bildirim ve toplu posta) ayrı bir üründür; bu servis onun içine girmez. Graph sertifika kodu (`internal/msauth`) skynotify-backend'den kopyadır; dosya başında kaynak commit yazar.

Bu sürümde: sağlık uçları, metrik, API belgesi, Keycloak ile `/v1/me`, adres eşlemesi (kim hangi kulüp adresini kullanıyor), `info@`'yu dizine alan okuyucu (sınıflama, konuşma, kim neyi görür), "Benim postalarım"ın okuma uçları (liste, konuşma, ileti, ek, durumlar, arama, DK salt okur) ve kişinin kendi kulüp adresinden yeni posta göndermesi (ekler, sınırlar, gönderim sonrası `from` denetimi). Yanıt, tümünü yanıtla ve ilet (bilet 16), taslak ve imza (bilet 17) de var. Ekip kutusu "info@ / Sahipsiz" (bilet 18): okuma, ekip için tek durum, kişiye atama, `info@` adına gönderim ve yanıt, denetim kaydı. Ekip taslakları (`/v1/team/drafts`) henüz yok.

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
| `POST/GET /v1/me/drafts`, `GET/PATCH/DELETE /v1/me/drafts/{id}`, `POST /v1/me/drafts/{id}/attachments`, `DELETE …/attachments/{aid}`, `POST /v1/me/drafts/{id}/send` | Kişinin taslakları: yeni (ya da yanıt/ilet), otomatik kayıt, ekler, gönderim, silme (bilet 17). |
| `GET/PUT /v1/me/signature`, `GET/PUT /v1/team/signature` | Kişinin ve ekibin imzası, sınırlı HTML (bilet 17). |
| `GET /v1/me/sends?state=…`, `GET /v1/me/sends/{id}` | Çağıranın gönderimleri: durum (`sending`, `sent`, `unknown`, `failed`, `confirmed`, `from_mismatch`), sayılar, bulunduysa gönderilmiş kopyanın ileti kimliği. İçerik yok. |
| `GET /v1/team/threads?view=…&source=…`, `…/threads/{id}`, `…/messages/{id}`, `…/messages/{id}/attachments/{aid}`, `…/messages/{id}/remote-images/{n}`, `/v1/team/search`, `/v1/team/counts` | "info@ / Sahipsiz": `open` (varsayılan), `assigned`, `starred`, `sent`, `drafts` (boş), `archive`, `junk`, `trash`; `source=info|unowned`; `hint` ve `assigned_to`. `skymail:manage`, ya da `skymail:read` (DK salt okur; açış denetim kaydına). |
| `POST /v1/team/messages/{id}/{action}`, `POST /v1/team/messages/batch`, `POST /v1/team/trash/empty` | Ekibin durumu (bütün YK için tek): `read`, `unread`, `star`, `unstar`, `archive`, `unarchive`, `trash`, `restore`. Çöp denetim kaydına. `skymail:manage`. |
| `POST /v1/team/messages/{id}/assign`, `…/unassign` | İletiyi etkin kulüp adreslerine ver / geri al: `{"addresses": [...]}`. `skymail:manage`. |
| `POST /v1/team/reassign`, `POST /v1/team/reassign/{id}/revoke` | Ayrılanın postalarını halefe: `{"from_sub", "to_sub"}`; geri alma yalnız o atamanın getirdiğini kaldırır. `skymail:manage`. |
| `POST /v1/team/messages`, `POST /v1/team/messages/{id}/reply`, `…/reply-all`, `…/forward`, `GET /v1/team/messages/{id}/compose?mode=…` | Ekip kutusundan gönderim: `from` varsayılan `info@`, ya da çağıranın kendi etkin adresi. `skymail:manage`. |
| `GET /v1/team/sends`, `GET /v1/team/sends/{id}` | Çağıranın kendi gönderimleri (adresi olmayan YK üyesi için). `skymail:manage`. |
| `GET /v1/people` | DK: etkin adresi olan herkes. `skymail:read`. |
| `GET /v1/people/{sub}/threads`, `…/threads/{id}`, `…/messages/{id}`, `…/messages/{id}/attachments/{aid}`, `…/messages/{id}/remote-images/{n}`, `…/search` | DK: bir kişinin "Benim postalarım"ı, salt okur; açış denetim kaydına. `skymail:read`. |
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

`address_periods`, `sends` (gönderim UUID'si, gönderen, `from`; bilet 15: durum, hata, taslak kimliği, `Idempotency-Key` ve istek özeti, alıcı/ek sayısı, boyut, gönderim ve denetim zamanı, bulunan gönderilmiş kopya; bilet 40: dış alıcı sayısı), `send_requests` (kişinin son dakikadaki gönderim istekleri), `send_attempts` (son 5 dakikada Graph'a giden denemeler ve taslak yüklemeleri: gönderen, zaman, bayt, ileti mi), `drafts` (taslağın sahibi, türü, yanıtladığı ileti, alıcılar, konu, boyut, revizyon, son gönderimi), `signatures`, `threads`, `messages` (değişmez kimlik, `internetMessageId`, yön, konuşma, tarih, konu, gönderen, alıcılar, Bcc yalnız gönderilmiş kopyada, ön izleme, düz metin, ekli, önem, junk, SCL, ipucu, sınıf, gönderim UUID'si (yalnız gönderilmiş kopyada), `In-Reply-To`, `References`), `access`, `reader_state` (kip başına açılış (yalnız `on`), işaret, son yoklama, son hata, son gece uzlaştırması).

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

**Ekler:** içerik türü Graph'ınki yalnız izin listesindeyse (PNG, JPEG, GIF, WebP, PDF), yoksa `application/octet-stream`; `X-Content-Type-Options: nosniff`; `Cache-Control: no-store`; `inline=1` yalnız görselde (PNG, JPEG, GIF, WebP), PDF ve öbürü `Content-Disposition: attachment` (PDF ön izlemesi bilet 23); PDF dışındaki yanıtlarda `Content-Security-Policy: sandbox`. Dosya adından biçim karakterleri (Unicode Cf: yön denetimleri U+200E, U+200F, U+202A–U+202E, U+2066–U+2069, sıfır genişlikliler, yumuşak tire) ve denetim karakterleri atılır. Liste `$select=id,name,contentType,size,isInline` ile içeriksiz okunur; gövde `cid:` andığında satır içi ekler tek tek okunup `contentId` eşlenir (en çok 20).

**Uzak görsel vekili** (`internal/imageproxy`; bilet 23'ün 03.12 kararı): yalnız iletinin kendi gövdesindeki adresler (istemci adres veremez). Kulüp alan adı (her yazımıyla) ilk istekte ve her yönlendirmede reddedilir. Bağlanılan adres bağlanırken denetlenir: yalnız genel internet (loopback, özel, link-local, site-local, CGNAT, çok noktaya yayın, belgeleme, NAT64, 6to4 ve rölesi, IPv4 uyumlu/çevrilmiş IPv6, IETF ayrılmış … değil), port 80/443, vekil yok, çerez ve referrer yok, en çok 3 yönlendirme, 10 sn. Yanıt baytlarıyla PNG, JPEG, GIF ya da WebP olmalı (SVG değil), en çok 5 MB. Gövdedeki adresler 15 dk bellekte tutulur.

**DK denetim kaydı:** DK'nın her konuşma, ileti, ek ve uzak görsel açışı, içerik verilmeden önce `audit_log`'a: `mail.thread_opened`, `mail.message_opened`, `mail.attachment_opened`, `mail.remote_image_opened`; `target` `message:<id>` ya da `thread:<id>`, ayrıntıda görünüm (ve ek kimliği ya da görsel numarası). Listesi ve araması da (Microsoft Purview'daki SearchQueryInitiated kalıbı): `mail.threads_listed` (görünüm, klasör, sayfa, süzgeçler) ve `mail.searched` (görünüm, arama metni `q`, klasör, süzgeçler), `target` görünüm. `actor_sub` DK. Yazılamazsa içerik verilmez. Kişinin kendi okuması ve araması yazılmaz.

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

- **Taslak** info@'nun Taslaklar'ında durur (Graph yazar, `from` açıkça kişinin etkin adresi; ekler, büyükleri de, doğrudan taslağa); sahibi ve listesi `drafts` tablosunda (okuyucu taslak okumaz; `/v1/me/threads?view=drafts` boş kalır, liste `GET /v1/me/drafts`). Kişinin taslağı yalnız onun: başkasınınki ve olmayan 404 `mail.draft_not_found`; DK taslak görmez. Ekip taslakları (`/v1/team/drafts`, bütün YK) henüz yok: tabloda `team` sütunu var; ayrı bilet.
- **Uçlar:** `POST /v1/me/drafts` (yeni; `answers` ile görülen bir iletiye yanıt/tümüne/ilet: Graph `createReply…`, Graph'ın koyduğu ekler kaldırılır, bilet 16'nın varsayılanları, alıntı gövdenin sonunda süzülmüş, ilette asıl ekler yeniden okunup denetlenir; 201), `GET /v1/me/drafts` (liste, en son kaydedilen önce), `GET /v1/me/drafts/{id}` (gövde ve ekler info@'dan; gövde giden gövdenin izin listesinden geçer), `PATCH /v1/me/drafts/{id}` (kaydet: olmayan alan kalır, gövde verilmezse ya da son yazılanla aynıysa (SHA-256 `body_hash`) yeniden yazılmaz ve sayılmaz, hiçbir şey değişmediyse Graph'a gidilmez; taslak gövdesi alıntı payıyla en çok ~3 MB; `revision` verilirse taslağınki olmalı, değilse 409 `mail.draft_changed`; bir kişinin taslak değişiklikleri sırayla, öncekini en çok 10 sn bekler), `POST /v1/me/drafts/{id}/attachments` (multipart `attachments`, yeni ek kuralları, 25 MB/25 ek), `DELETE /v1/me/drafts/{id}/attachments/{aid}`, `POST /v1/me/drafts/{id}/send` (`Idempotency-Key`), `DELETE /v1/me/drafts/{id}` (info@'dan gerçekten siler; 204; silmeden önce Graph'ta hâlâ taslak mı okunur, değilse yalnız kaydı unutulur, ileti silinmez). Kişi başına en çok 200 taslak (409 `mail.too_many_drafts`).
- **Gönderim:** yeni posta gibi: kayıt, sınırlar, tek gönderim, `from` yine yalnız etkin adres, en az bir alıcı; Kimden, alıcılar, konu ve önem listedeki kopyadan değil info@'daki taslaktan okunup yeniden denetlenir; istek özeti taslağı ve revizyonunu adlandırır (taslak değiştikten sonra aynı anahtar 422). Kayıt alınır alınmaz, Graph'a gitmeden `drafts.send_id` yazılır (gönderilirken de taslak sayılmaz: değiştirilmez, silinmez); `drafts.send_id` `sends`'e `ON DELETE RESTRICT` bağlıdır. Gönderim UUID'si gönderimde taslağa yazılır, adres `send`'den hemen önce yeniden denetlenir. Başarısız gönderim taslağı silmez (listede kalır, `last_send_id`); gitmiş olabilecek taslak artık taslak değildir: listelenmez, değiştirilmez, silinmez (info@'da gönderilmiş kopyadır); aynı anahtar gönderimi yeniden yanıtlar.
- **Yükleme sayımı:** taslağın kaydedilen gövdesi ve eklenen ekleri de kişinin ve kutunun 5 dakikalık bayt sınırına sayılır (`send_attempts.message = false`; kutunun dakikalık ileti sayımına girmez); gönderimde yeniden sayılmaz.
- **İmza:** `GET/PUT /v1/me/signature` (etkin adresle), `GET/PUT /v1/team/signature` (PUT `skymail:manage`, GET ayrıca DK). Sınırlı HTML sunucuda süzülür: kalın, italik, altı çizili, bağlantı (http/https/mailto), satır; başka öğe, öznitelik ya da görsel yok (metni kalır); en çok 10 000 karakter (400 `signature.too_long`); `""` kaldırır. Yazma penceresi Kimden'e göre ekler.

### Ekip kutusu: info@ / Sahipsiz

SPEC §6.4, §8, bilet 18; `internal/handlers/team.go`, `internal/handlers/team_send.go`, `internal/mail/assign.go`, göç `20261204050000_team`.

- **Kim:** bütün YK (`skymail:manage`) okur, durum değiştirir, atar, `info@` adına gönderir; adresi ya da `skymail:use`'u olmasa da. DK (`skymail:read`) görünümleri, iletileri, ekleri ve aramayı salt okur: her liste, arama ve açış denetim kaydına (`mail.threads_listed`, `mail.searched`, `mail.thread_opened`, `mail.message_opened`, `mail.attachment_opened`, `mail.remote_image_opened`; `view: team`); bütün yazma uçları 403. YK'nın ekip okuması kayda yazılmaz. `skymail:use` tek başına ekip kutusunu açmaz.
- **Görünümler:** `open` (info@'ya gelen ya da sahipsiz; atanmamış, arşivlenmemiş, gereksiz ya da çöpte değil), `assigned` (birine verilmiş; arşivde ya da çöpte değil), `starred`, `sent` (ekibin gördüğü her gönderilmiş öğe: `info@` adına), `drafts` (boş), `archive`, `junk`, `trash`. Süzgeç `source=info` (info@'ya gelen, onun adına giden, konuşmasındaki yanıt) ya da `unowned` (Bcc, bırakılmış adres, adressiz). İletide `hint`: `bcc`, `released_address`, `info` (alıcılarda `info@` var); `assigned_to` (adres, zaman). Ekipte `via` gösterilmez; Bcc listesini yalnız iletiyi SkyMail'den gönderen YK üyesi görür (ekip görünümünde de).
- **Durum ekip için tektir** (Outlook paylaşılan kutusu, Front ekip kutusu): biri okuyunca herkes için okunmuş; `message_states.updated_by` son değiştireni tutar. Exchange'teki `isRead`/bayrak değişmez. Çöpe atma (`mail.team_trashed`, ileti başına) ve çöpü boşaltma (`mail.team_trash_emptied`, ileti listesiyle) denetim kaydına. Boşaltılan çöpü DK `hidden: true` ile görmeye devam eder.
- **Atama:** `POST /v1/team/messages/{id}/assign` `{"addresses": [...]}` (1–20, büyük/küçük harf fark etmez): her biri **etkin** kulüp adresi olmalı (yoksa 409 `mail.assignee_not_active`, hiçbiri atanmaz). Sahibine `access via=assigned` (zaten görüyorsa satırı değişmez), `assignments` satırı; ileti kişinin "Benim postalarım"ına düşer (çöpe atmış ya da boşaltmışsa yeniden görünür), ekip "Atanan: X" görür ve ileti `open`'dan `assigned`'a geçer. Aynı kişiye yeniden atama bir şey değiştirmez; devralınmış ya da halefe atamayla gelmiş satır ise normal atamaya çevrilir (sayılır, kayda yazılır; halef ataması geri alınınca gitmez). **Atanmış iletiye gelen ve ekibin gördüğü yanıt atamayı devralır** (Front, Help Scout gibi): okuyucu, yanıtladığı iletinin geçerli atamalarını yeniye yazar (aynı adres dönemi, halef ataması ve kaynak ileti `origin_message_id`, `inherited`; denetimde `inherited: true`). Kişinin kendi yan konuşması (kendi adresinden info@'suz yanıt, dışarıdan yalnız ona gelen) atanana akmaz; halef ataması ayrıca yanıt ayrılanın, bugün kimsenin (ayrılan dahil) bekleyen ya da etkin adresi olmayan bir adresine geldiyse de devralınır. Okuyucu devralmadan önce ana iletinin atama satırlarını kilitler (`FOR KEY SHARE`): eşzamanlı geri alma devralınan satırı görür, atananın erişimi de `via=assigned` olur; konuşma "Atanan"da kalır. Konuşma kuralı (SPEC §6.2 adım 4) kişiye yalnız atamayla gelen erişimi saymaz: yanıt atanana yalnız geçerli atama varken, atama yoluyla düşer. Böylece `unassign` (kaynağı aynı ileti olan devralınmış atamalarıyla birlikte) ve halef geri alma sonraki yanıtları da keser. **Atama, verildiği adres dönemine (`address_periods.id`) bağlıdır** ve yalnız o dönem açıkken sayılır: adres bırakılınca ileti `open`'a döner, `assigned_to`'da görünmez, kişinin kendi görünümünde de atamayla gelen erişim açmaz; kişi adresi geri alınca (yeni dönem) eski atama kendiliğinden geçerli olmaz (sürpriz erişim yok), yalnız yeni atama. `…/unassign` atamayı ve yalnız atamayla gelen erişimi (ve o kişinin durumunu) kaldırır. Her ikisi `mail.assigned` / `mail.unassigned` (hedef `message:<id>`, ayrıntı `assignee_sub`).
- **Halefe:** `POST /v1/team/reassign` `{"from_sub", "to_sub"}`: ayrılanın görünümündeki her ileti (boşalttığı çöp hariç) halefin etkin adresine, kimliği olan tek bir halef atamasıyla (`reassignments`) atanır; yanıt `{"id", "assigned"}`. Ayrılanın `pending` ya da `active` adresi varsa 409 `mail.person_still_active` (postası hâlâ onun; YK başkasının "Benim postalarım"ını böyle açamaz; adres satırları işlem boyunca kilitli), hiç adresi olmamışsa 404 `mail.person_not_found`, halefin etkin adresi yoksa 409 `mail.assignee_not_active`. Ayrılanın görünümü kalır (DK okur). Denetim: `mail.reassigned` (hedef `reassignment:<id>`, ayrılan, halef, ileti listesi). Bu iletiler ekibin olmadığı için `…/unassign` ile değil, `POST /v1/team/reassign/{id}/revoke` ile geri alınır: yalnız o atamanın satırları ve getirdiği erişim gider (`mail.reassignment_revoked`, ileti listesi); yeniden geri alma 404 `mail.reassignment_not_found`.
- **Gönderim:** `POST /v1/team/messages` ve `…/{id}/reply|reply-all|forward`, `GET …/{id}/compose`: bilet 15–16'nın uçları, `from` varsayılan `info@` (yanıt ve ilette: ileti çağıranın kendi etkin adresine de geldiyse o, SPEC §7.1), ya da çağıranın kendi etkin adresi (başkası, artı etiketi, işlev adı 403 `mail.from_not_allowed`). `info@` adına gönderimde kişinin adresi denetlenmez, From'da kişinin adı yazmaz; kişinin kendi sınırlarından ve kutunun sınırlarından (`Reserve`, bilet 40) düşer, `Idempotency-Key`, tek gönderim ve okuyucunun `from` denetimi aynıdır. Her `info@` adına gönderim `Reserve`'ün işleminde denetim kaydına: `mail.team_sent`, hedef `send:<uuid>`, ayrıntı tür ve yanıtlanan ileti; içerik ve alıcı yok. Kişinin kendi adresinden gönderimi onundur, kayda yazılmaz. Kişi "Benim postalarım"ından `info@` adına gönderemez.
- **Henüz yok:** ekip taslakları (`/v1/team/drafts`), "Açık"ta ileti varsa YK'ya günlük özet (bilet 19). Hesap silme (bilet 20): kişinin `assignments` satırları (ve `reassignments`'ta halef olduğu satırlar) silinmeli; `message_states.updated_by`, `assignments.assigned_by`, `reassignments.assigned_by/revoked_by/from_sub` içindeki sub'ı null'lanmalı (ya da satır silinmeli).

### Sahte Graph

`SKYMAIL_GRAPH=fake` (`internal/graph/fakegraph`): bellek içi `info@` kutusu, Graph'ın HTTP dilini süreç içinde konuşur; gerçek `internal/graph` istemcisi ona karşı çalışır. Liste sorgusu (`$filter`, `$orderby`, `$select`, `$expand`, `$top`, `$skip`), taslak, `sendMail`, `send`, `createReply`/`createReplyAll`/`createForward` (ilet asıl iletinin eklerini, yanıt satır içi görsellerini taslağa koyar, Exchange gibi), taslaktan ek silme, ek (doğrudan en çok 3 MB, 3–150 MB upload session), ileti en çok 25 MB. Testler için: belirli yola hata (`FailNextOn`), gönderimi `from`'a bakmadan kutudan çıkarma (`IgnoreFrom`: gönderim sonrası denetimin yakaladığı durum), gelen iletiye sahte özellik (`Inbound.Properties`). Kiracı denemesinin bulguları: takma ad gönderebilir, başka adres `ErrorSendAsDenied`; `from` yazılmayan yanıt `info@`'dan, yeni `conversationId` ile (D2); kutuya Bcc ile gelen kopyada takma ad yok, yalnız `X-MS-Exchange-Organization-Recipient-P2-Type: Bcc` (D3); gönderim UUID'si yalnız gönderilmiş kopyada. Sandbox'ta takma ad sihirbazı koşmadığı için alan adındaki her adres takma addır. Kutu bellektedir: görev yeniden başlayınca boşalır, dizin kalır.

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
| `SKYMAIL_SEND_MESSAGES_PER_MINUTE` | | `10` | Kişinin dakikadaki ileti sınırı (1–30). |
| `SKYMAIL_SEND_RECIPIENTS_PER_DAY` | | `300` | Kişinin herhangi 24 saatteki alıcı sınırı (1–10 000, kutunun günlüğünden büyük olamaz). |
| `SKYMAIL_SEND_RECIPIENTS_PER_MESSAGE` | | `100` | İleti başına alıcı (To+Cc+Bcc) sınırı (1–500, kişinin ve kutunun günlüğünden büyük olamaz). |
| `SKYMAIL_SEND_MB_PER_5_MINUTES` | | `50` | Kişinin herhangi 5 dakikada Graph'a giden gövde ve ekleri, MB (3 MB altı ek base64: ×4/3; 34–140, kutununkinden büyük olamaz). |
| `SKYMAIL_SEND_MAILBOX_MESSAGES_PER_MINUTE` | | `25` | Kutudan (herkes birlikte) dakikada ileti (1–30; Exchange kutu başına 30). |
| `SKYMAIL_SEND_MAILBOX_RECIPIENTS_PER_DAY` | | `8000` | Kutudan herhangi 24 saatte alıcı, kulüp içi dahil (1–10 000; Exchange'in kutu başına alıcı oranı sınırı 10 000, Outlook'tan info@ gönderimi de oraya sayılır). Dış alıcı sınırı bundan büyük olamaz. |
| `SKYMAIL_SEND_MAILBOX_EXTERNAL_RECIPIENTS_PER_DAY` | | `800` | Kutudan herhangi 24 saatte `yildizskylab.com` dışı alıcı (1–10 000). Kiracının TERRL'i 10 000 ve SkyNotify'la ortak (`SKYNOTIFY_DAILY_RECIPIENT_BUDGET` 9 000): ikisinin toplamı 10 000'in altında kalmalı. |
| `SKYMAIL_SEND_MAILBOX_MB_PER_5_MINUTES` | | `120` | Kutudan herhangi 5 dakikada Graph'a giden gövde ve ek, MB (3 MB altı ek base64: ×4/3; 34–140; Graph kutu başına 150, sayılmayan JSON ve Outlook için 10 MB pay). |
| `CORE_URL` | | | core'un Docker ağındaki adresi: core'un Dokploy Swarm servis adı ve `PORT`'u (varsayılan 8080), `http://<core Swarm servis adı>:8080` (production `sky-lab-production-core-8qn0in`, sandbox `sky-lab-sandbox-core-ljnbrl`). DK'nın Kişiler listesindeki adlar core'dan (`POST /v1/members/resolve`, core'un `members:read`'i; core `docs/club-members.md`): 10 dk bellekte, core yanıt vermezse ya da 429/503'te (`Retry-After` kadar core'a gidilmez) liste adsız gelir. Yoksa adlar hiç sorulmaz. |
| `KEYCLOAK_SERVICE_CLIENT_ID` | | `skymail-service` | SkyMail'in servis hesabı (client credentials); token'ı `KEYCLOAK_REALM_URL`'nin token ucundan, süresinden 30 sn önceye dek saklanır. |
| `KEYCLOAK_SERVICE_CLIENT_SECRET` | `CORE_URL` varken | | Servis hesabının sırrı (Dokploy'da OpenBao referansı). Ortam değişkeni deploy'da gelir: rotator `skymail-service`'in sırrını döndürünce skymail-backend yeniden deploy edilmeli (ADR-0050). Hata iletisi değeri anmaz. |
| `GRAPH_TENANT_ID`, `GRAPH_CLIENT_ID`, `GRAPH_CLIENT_KEY`, `GRAPH_CLIENT_CERT` | `SKYMAIL_GRAPH=graph` ve okuyucu açıkken (okuma uçlarının gövde ve ekleri ve gönderim de ister) | | `skylab-skymail` uygulama kaydının sertifikası (SPEC §11): kiracı, uygulama kimliği, özel anahtar (Dokploy'da OpenBao referansı) ve açık sertifika. `internal/msauth` okur; hata iletisi hiçbir değeri anmaz. |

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
