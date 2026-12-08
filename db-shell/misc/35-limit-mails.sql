-- 35 — Limit mailleri (Fatih 7 Aralik 2026 listesi madde 2; cevaplar 8 Aralik 10:37)
--
-- Istek: limite yaklasinca ve limit dolunca sahibe otomatik mail.
--   a) hem depolama (storage_gb) hem foto/video adedi (media_count)
--   b) %80 ve %100
--   c) yalniz sahibe (events.admins[1])
--
-- events.limit_mails: gonderilen mailler, anahtar "<metric>_<level>" (storage_80, storage_100,
-- media_80, media_100), deger {"at": zaman, "limit": o anki limit}. Ayni limitle ikinci mail
-- gitmez; paket yukseltilir ya da ek GB alinirsa limit degisir ve esik yeniden gecildiginde
-- mail yeniden gider.
-- Yazan/okuyan: storage_cron/limit_mail.go (10 dakikada bir + limit yuzunden reddedilen yukleme).
--
-- Yetki: auth'un events uzerinde tablo duzeyinde SELECT'i var (RLS satirlarinda okunur, gizli
-- degil); UPDATE kolon duzeyinde verildigi icin istemci bu kolona yazamaz.
--
-- Tekrar calistirmak guvenli. Geri alma: ALTER TABLE events DROP COLUMN limit_mails;

BEGIN;

ALTER TABLE events ADD COLUMN IF NOT EXISTS limit_mails JSONB NOT NULL DEFAULT '{}'::jsonb;

DO $$
DECLARE
    v_col INT;
    v_upd INT;
BEGIN
    SELECT COUNT(*) INTO v_col FROM information_schema.columns
     WHERE table_name = 'events' AND column_name = 'limit_mails';
    SELECT COUNT(*) INTO v_upd FROM information_schema.column_privileges
     WHERE table_name = 'events' AND column_name = 'limit_mails'
       AND grantee IN ('auth', 'webanon', 'guest') AND privilege_type IN ('UPDATE', 'INSERT');
    IF v_col <> 1 OR v_upd <> 0 THEN
        RAISE EXCEPTION '35: kolon=% istemci_yazma=%', v_col, v_upd;
    END IF;
    RAISE NOTICE '35 ok: limit_mails kolon=% istemci_yazma=%', v_col, v_upd;
END $$;

NOTIFY pgrst, 'reload schema';

COMMIT;
