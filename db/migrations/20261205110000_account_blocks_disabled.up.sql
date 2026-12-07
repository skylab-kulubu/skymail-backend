-- Why a person is blocked on /v1 (internal/accessgate; README "Hesap erişim
-- kapısı"): erasure (core.account.erasure_started or core's Erasure command;
-- for good) or disabled (core.account.disabled: Keycloak's account turned
-- off; core.account.enabled takes the row away). An erasure overrides a
-- disabled row, never the other way.
ALTER TABLE account_blocks
    ADD COLUMN reason text NOT NULL DEFAULT 'erasure' CHECK (reason IN ('erasure', 'disabled'));
-- deneme: birleşmiş göç değişirse göç denetimi kırmızı olmalı (kapatılacak, birleştirilmez)
