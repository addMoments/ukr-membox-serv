-- 33: Buyuk musteriye ozel paket (Fatih 7 Aralik 2026, 28 Ekim'deki "stadium / festival" istegi).
--
-- Admin, Admin > Products'ta mevcut bir paketten kopya bir "musteriye ozel paket" (products satiri,
-- options.custom_package = true, is_enabled = false) olusturur ve ayni paket formuyla duzenler: fiyat, GB,
-- yukleme / saklama suresi, misafir, foto-video, misafir basina dosya ve GB, album, collaborator.
-- Paket icin tek kullanimlik bir link uretilir (bu tablo). Linki ilk acan kisi (Fatih: "link work with
-- whoever opens it") hesabiyla paketi alir: odenmis sayilan bir siparis (provider 'custom') ve etkinlik
-- acilir. Odeme sitenin disinda (LiqPay linki), etkinlik hemen kullanilabilir (Fatih: "No need confirm
-- for payment").
--
-- Bu tablo yalniz backend'den okunur: RLS acik, politika yok, auth/webanon'a yetki yok. Token linkin
-- kendisi oldugu icin istemciye yalniz admin listesinde ve link sahibine gider.
--
-- SIRA: bu dosya -> backend -> frontend. Eski backend tabloyu okumaz; tablo bos kalir.
-- Tekrar calistirma guvenli (IF NOT EXISTS). Tek transaction, COMMIT'ten once kendini dogrular.

BEGIN;

CREATE TABLE IF NOT EXISTS custom_package_links (
    uid          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    product_uid  UUID NOT NULL REFERENCES products(uid),
    token        TEXT NOT NULL UNIQUE,
    client_note  TEXT NOT NULL DEFAULT '',
    created_by   UUID REFERENCES users(uid) ON DELETE SET NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at   TIMESTAMPTZ,
    claimed_by   UUID REFERENCES users(uid) ON DELETE SET NULL,
    claimed_at   TIMESTAMPTZ,
    -- Etkinlik kalici silinirse (2.15) ya da siparis temizlenirse link kaydi kalir, baglanti bosalir.
    purchase_uid UUID REFERENCES purchases(uid) ON DELETE SET NULL,
    event_uid    UUID REFERENCES events(uid) ON DELETE SET NULL
);

CREATE INDEX IF NOT EXISTS custom_package_links_product_uid_idx ON custom_package_links (product_uid);

-- Bir pakette ayni anda en fazla bir acik (alinmamis, iptal edilmemis) link.
CREATE UNIQUE INDEX IF NOT EXISTS custom_package_links_one_open_idx
    ON custom_package_links (product_uid)
    WHERE claimed_at IS NULL AND revoked_at IS NULL;

ALTER TABLE custom_package_links ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON custom_package_links FROM PUBLIC;
REVOKE ALL ON custom_package_links FROM auth;
REVOKE ALL ON custom_package_links FROM webanon;

DO $$
DECLARE
    v_table  INT;
    v_rls    BOOLEAN;
    v_grants INT;
BEGIN
    SELECT COUNT(*) INTO v_table FROM information_schema.tables WHERE table_name = 'custom_package_links';
    SELECT relrowsecurity INTO v_rls FROM pg_class WHERE relname = 'custom_package_links';
    SELECT COUNT(*) INTO v_grants FROM information_schema.role_table_grants
     WHERE table_name = 'custom_package_links' AND grantee IN ('auth', 'webanon', 'PUBLIC');
    RAISE NOTICE 'custom_package_links table=% rls=% client_grants=%', v_table, v_rls, v_grants;
    IF v_table <> 1 OR NOT v_rls OR v_grants <> 0 THEN
        RAISE EXCEPTION 'custom_package_links check failed';
    END IF;
END $$;

COMMIT;
