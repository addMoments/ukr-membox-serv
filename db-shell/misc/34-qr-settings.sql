-- 34 — QR ayarlari sunucuda (Fatih 7 Aralik 2026 listesi madde 6, video 8 Aralik 10:41)
--
-- Sorun: QR sayfasi renk/desen ayarini tarayicida (IndexedDB) tutuyordu, logo yolunu hic
-- tutmuyordu; sayfa her acildiginda QR'i bu ayarlarla yeniden uretiyordu. Sonuc: sayfaya
-- donen (ya da baska cihazdan / co-admin olarak acan) host, misafirlerin gordugu ve basilan
-- QR'daki logoyu farkinda olmadan siliyordu.
--
-- Cozum: events.qr_settings — hedef basina son uretilen QR ayari.
--   Anahtar: "event" (ana QR) ya da albumun uid'i.
--   Deger:   {"fgColor","bgColor","shape","logo","noLogo"}
-- Yazan: routes/qr.go saveQRSettings (POST /api/qr/{event} ve /api/qr/{event}/album/{album}).
-- Okuyan: GET /api/qr/{event}/settings (yalniz etkinlik yoneticisi).
--
-- Yetki: auth rolunun events uzerinde tablo duzeyinde SELECT'i var, yani kolon RLS'in izin
-- verdigi satirlarda okunabilir; icerik gizli degil (logo zaten herkese acik QR'da). UPDATE
-- kolon duzeyinde verildigi icin yeni kolona istemci yazamaz.
--
-- Tekrar calistirmak guvenli. Geri alma: ALTER TABLE events DROP COLUMN qr_settings;

BEGIN;

ALTER TABLE events ADD COLUMN IF NOT EXISTS qr_settings JSONB NOT NULL DEFAULT '{}'::jsonb;

DO $$
DECLARE
    v_col INT;
    v_upd INT;
BEGIN
    SELECT COUNT(*) INTO v_col FROM information_schema.columns
     WHERE table_name = 'events' AND column_name = 'qr_settings';
    SELECT COUNT(*) INTO v_upd FROM information_schema.column_privileges
     WHERE table_name = 'events' AND column_name = 'qr_settings'
       AND grantee IN ('auth', 'webanon', 'guest') AND privilege_type IN ('UPDATE', 'INSERT');
    IF v_col <> 1 OR v_upd <> 0 THEN
        RAISE EXCEPTION '34: kolon=% istemci_yazma=%', v_col, v_upd;
    END IF;
    RAISE NOTICE '34 ok: qr_settings kolon=% istemci_yazma=%', v_col, v_upd;
END $$;

NOTIFY pgrst, 'reload schema';

COMMIT;
