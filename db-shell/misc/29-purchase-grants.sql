-- 29 — Hostlar siparis tablolarina PostgREST ile yazamaz (27 Kasim 2026)
--
-- Acik: setup.sql (5. bolum) auth rolune public semadaki her tabloda SELECT/INSERT/UPDATE/DELETE verdi;
--   siparis tablolarinda RLS yalniz "kendi siparisi" (buyer_uid = current_user_uid()) diyor. Giris yapmis
--   bir host kendi token'iyla db.addmoments.com.ua uzerinden:
--   * kendi odenmemis yukseltme siparisine upgrade_applied_at yazabiliyordu -> paket ve ek urunler
--     (features.go / event_tier.go bu alani okur) odemesiz aciliyordu (yerelde ROLLBACK'li denendi);
--   * purchases + carts + cart_items satirlarini kendisi ekleyip events'e INSERT ile paketli etkinlik
--     acabiliyordu; kendi etkinligini cop/silme akisi disinda DELETE edebiliyordu.
--   Canli veride kullanildigina dair iz yok (purchase-grants-check.sh, 27 Kasim).
--
-- Ne: auth'tan purchases, carts, cart_items icin INSERT/UPDATE/DELETE; events icin INSERT/DELETE alinir.
--   SELECT ve events'in kolon bazli UPDATE'i (name, event_type, description, welcome_message, image,
--   settings, activation_date) kalir; frontend yalniz bunlari kullanir.
-- Neden guvenli: frontend bu tablolara PostgREST ile hic yazmiyor (sepet yerel state, siparis/odeme/
--   yukseltme/ek urun/silme serv API'sinden). Backend, migration betikleri ve izleyici tablolarin sahibi
--   membox_dbusr ile baglanir; webanon'un bu tablolarda zaten yetkisi yok.
--
-- Geri alma:
--   GRANT INSERT, UPDATE, DELETE ON purchases, carts, cart_items TO auth;
--   GRANT INSERT, DELETE ON events TO auth;

BEGIN;

REVOKE INSERT, UPDATE, DELETE ON purchases, carts, cart_items FROM auth;
REVOKE INSERT, DELETE ON events FROM auth;

DO $$
DECLARE
    t TEXT;
    p TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['purchases', 'carts', 'cart_items'] LOOP
        FOREACH p IN ARRAY ARRAY['INSERT', 'UPDATE', 'DELETE'] LOOP
            IF has_table_privilege('auth', t, p) OR has_table_privilege('webanon', t, p) THEN
                RAISE EXCEPTION '29: % on % hala acik, geri aliniyor', p, t;
            END IF;
            IF NOT has_table_privilege(current_user, t, p) THEN
                RAISE EXCEPTION '29: % kendi % yetkisini kaybetti, geri aliniyor', current_user, t;
            END IF;
        END LOOP;
        IF NOT has_table_privilege('auth', t, 'SELECT') THEN
            RAISE EXCEPTION '29: auth % SELECT yetkisini kaybetti, geri aliniyor', t;
        END IF;
    END LOOP;
    IF has_table_privilege('auth', 'events', 'INSERT') OR has_table_privilege('auth', 'events', 'DELETE') THEN
        RAISE EXCEPTION '29: events INSERT/DELETE hala acik, geri aliniyor';
    END IF;
    IF NOT has_table_privilege('auth', 'events', 'SELECT')
       OR NOT has_column_privilege('auth', 'events', 'name', 'UPDATE')
       OR NOT has_column_privilege('auth', 'events', 'settings', 'UPDATE')
       OR NOT has_column_privilege('auth', 'events', 'activation_date', 'UPDATE')
       OR has_column_privilege('auth', 'events', 'active_until', 'UPDATE') THEN
        RAISE EXCEPTION '29: events SELECT / kolon UPDATE yetkileri beklenen gibi degil, geri aliniyor';
    END IF;
    RAISE NOTICE '29 ok';
END;
$$;

COMMIT;
