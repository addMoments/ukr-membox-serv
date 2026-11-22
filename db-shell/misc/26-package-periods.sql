-- 26 — Paket sureleri: link (yukleme) suresi ve saklama suresi ayri (Fatih, 20 Kasim 2026 10:58, 2.5)
--
-- Istek: "Activation date can be set earlier than event date. Client can choose this date himself.
--   Link period start from activation date: Free 7 days, Mini 31, Classic 90, Premium 180.
--   Storage Period: Free 7 days, Mini 90, Classic 180, Premium 365."
--
-- Aktivasyon tarihini host zaten kendisi seciyor (Ayarlar > Activation date, etkinlik tarihinden bagimsiz);
-- bu dosya yalnizca paket surelerini yazar. 25-storage-from-activation.sql ile dort pakette
-- storage_from_activation acik: storage_days aktivasyondan itibaren TOPLAM sure. Yani:
--   free      activation_days   7, storage_days   7  -> link 7 gun, dosyalar 7. gunde silinir
--   standard  activation_days  31, storage_days  90  -> link 31 gun, dosyalar 90 gun
--   plus      activation_days  90, storage_days 180  -> link 90 gun, dosyalar 180 gun
--   premium   activation_days 180, storage_days 365  -> link 180 gun, dosyalar 365 gun
-- Paket kartlarindaki metinler (1 ay / 3 ay, 3 ay / 6 ay, 6 ay / 12 ay) zaten bu sureleri yaziyor.
--
-- Var olan etkinliklerin tarihleri DEGISMEZ (trigger yalnizca INSERT'te ve activation_date degisince hesaplar;
-- 22 Kasim'da canlida baslamamis etkinlik yoktu). Yukseltmede (apply_event_upgrade) yeni paketin sureleri
-- GREATEST ile uygulanir, asla kisaltmaz.
-- Sureler sonradan Admin > Products'tan degistirilebilir.
--
-- Geri alma (eski degerler): free 7/7, standard 30/31, plus 31/90, premium 31/180:
--   UPDATE products SET options = options || '{"activation_days": 30, "storage_days": 31}' WHERE id = 'standard'; ...

BEGIN;

UPDATE products p
   SET options = p.options || jsonb_build_object('activation_days', v.activation_days, 'storage_days', v.storage_days)
  FROM (VALUES ('free', 7, 7), ('standard', 31, 90), ('plus', 90, 180), ('premium', 180, 365))
       AS v(id, activation_days, storage_days)
 WHERE p.id = v.id
   AND p.is_add_on = FALSE;

DO $$
DECLARE
    v_ok   INT;
    v_flag INT;
BEGIN
    SELECT COUNT(*) INTO v_ok FROM products
     WHERE (id, (options->>'activation_days')::INT, (options->>'storage_days')::INT) IN
           (('free', 7, 7), ('standard', 31, 90), ('plus', 90, 180), ('premium', 180, 365));
    SELECT COUNT(*) INTO v_flag FROM products
     WHERE id IN ('free', 'standard', 'plus', 'premium')
       AND COALESCE((options->>'storage_from_activation')::BOOLEAN, FALSE);
    RAISE NOTICE 'periods_ok=% storage_from_activation=% after_upload standard=% plus=% premium=%',
        v_ok, v_flag,
        (SELECT package_storage_after_upload(options) FROM products WHERE id = 'standard'),
        (SELECT package_storage_after_upload(options) FROM products WHERE id = 'plus'),
        (SELECT package_storage_after_upload(options) FROM products WHERE id = 'premium');
    IF v_ok <> 4 OR v_flag <> 4 THEN
        RAISE EXCEPTION '26 dogrulama tutmadi, geri aliniyor';
    END IF;
END;
$$;

COMMIT;
