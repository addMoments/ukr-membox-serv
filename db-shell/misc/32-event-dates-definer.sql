-- 32 — Etkinlik tarihleri, tarihi kim degistirirse degistirsin paketten hesaplanir (6 Aralik 2026)
--
-- Fatih, 5 Aralik 2026: "Classic Test" 3 Aralik'ta aktive edildi, link 17 Aralik (2 hafta), saklama 31 Aralik
--   (1 ay) gosteriyor. Classic = link 90 gun, saklama 365 gun olmali.
--
-- Kok neden: activation_date'i host PostgREST ile (kendi token'i, rol auth) degistirir; enforce_event_dates
--   tetikleyicisi o kullanicinin yetkisiyle calisir. Paket gunlerini okuyan get_event_activation_days /
--   get_event_storage_days -> event_core_product_uid siparis tablolarini okur; purchases/carts/cart_items RLS'i
--   yalniz "kendi siparisi" (buyer_uid = current_user_uid()). Tarihi siparisi veren degil de etkinligin ortak
--   yoneticisi (admins dizisindeki baska bir kullanici) degistirince paket gorunmez, fonksiyonlar 14 gun
--   varsayilanina duser: aktivasyon + 14 gun link, + 14 gun saklama. Classic test'te alici Fatih, etkinlikte
--   3 ortak yonetici daha var; 3 Aralik + 14 = 17 Aralik, + 14 = 31 Aralik birebir tutuyor. Canlida baska
--   etkilenen etkinlik yok (event-dates-14-check.sh, 6 Aralik).
--
-- Ne: iki tarih tetikleyicisi SECURITY DEFINER olur (sahibi membox_dbusr, tablolarin sahibi, FORCE RLS yok),
--   paket gunlerini tum siparislerden okur. Tetikleyiciler yalniz tarih hesaplar, veri dondurmez; yetki
--   kurallari (aktivasyondan sonra tarih degismez, admin istisnasi) aynen kalir. search_path sabitlenir.
--   Sonra Classic test etkinliginin tarihleri paketten yeniden hesaplanir (3 Mart 2027 / 3 Aralik 2027).
--
-- Geri alma:
--   ALTER FUNCTION enforce_event_dates() SECURITY INVOKER RESET search_path;
--   ALTER FUNCTION enforce_event_dates_on_insert() SECURITY INVOKER RESET search_path;
--   (Classic test tarihleri: active_until '2026-12-17 00:00+00', storage_until '2026-12-31 00:00+00')

BEGIN;

ALTER FUNCTION enforce_event_dates() SECURITY DEFINER SET search_path = public, pg_temp;
ALTER FUNCTION enforce_event_dates_on_insert() SECURITY DEFINER SET search_path = public, pg_temp;

-- Classic test (Fatih'in test etkinligi): tetikleyiciyle ayni formul, sahibin yetkisiyle.
UPDATE events e
   SET active_until  = e.activation_date + make_interval(days => get_event_activation_days(e.uid))
                       + make_interval(months => event_extra_upload_months(e.uid)),
       storage_until = e.activation_date + make_interval(days => get_event_activation_days(e.uid))
                       + make_interval(months => event_extra_upload_months(e.uid))
                       + make_interval(days => get_event_storage_days(e.uid))
                       + make_interval(months => event_extra_storage_months(e.uid))
                       + CASE WHEN e.storage_extended_at IS NOT NULL THEN INTERVAL '30 days' ELSE INTERVAL '0' END,
       storage_warning_mail_sent_at = NULL
 WHERE e.uid = '0cd6b542-2ee1-4442-afa3-277e23d0cac4'
   AND e.active_until = '2026-12-17 00:00+00'
   AND e.storage_until = '2026-12-31 00:00+00';

DO $$
DECLARE
    v_until TIMESTAMPTZ;
    v_stor  TIMESTAMPTZ;
BEGIN
    IF NOT (SELECT prosecdef FROM pg_proc WHERE oid = 'enforce_event_dates()'::regprocedure)
       OR NOT (SELECT prosecdef FROM pg_proc WHERE oid = 'enforce_event_dates_on_insert()'::regprocedure) THEN
        RAISE EXCEPTION '32: tetikleyiciler SECURITY DEFINER olmadi, geri aliniyor';
    END IF;
    SELECT active_until, storage_until INTO v_until, v_stor
      FROM events WHERE uid = '0cd6b542-2ee1-4442-afa3-277e23d0cac4';
    RAISE NOTICE '32 ok; Classic test active_until=% storage_until=%', v_until, v_stor;
END;
$$;

COMMIT;
