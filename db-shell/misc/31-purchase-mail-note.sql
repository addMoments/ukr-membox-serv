-- 31 — Satin alma (aktivasyon) mailine paket basina not: Canva tasarim linki
--      (Fatih 2 Aralik 2026, WhatsApp 12:40)
--
-- Istek: "can we add below text to automatic mail message after purchase. This message will go
-- except Free and Mini user. Classic, Premium, all 3 School packages, Hero will receive below message."
--   Classic = plus, Premium = premium, okul = special_class / special_grade / special_school,
--   Hero = special_hero. Free (free, free_test) ve Mini (standard) almaz.
--
-- Anahtar: products.options.purchase_mail_note (duz metin; adresler mailde link olur, satir sonu <br>).
-- Okuyan: routes/activation_mail.go purchaseMailNote — odeme callback'i ve admin "yeniden gonder".
-- Yukseltme siparislerine aktivasyon maili gitmez (bu not da gitmez).
--
-- CANLI VERIYE YAZAR: 6 paketin options'i. Tekrar calistirmak guvenli (ayni deger).
-- Geri alma: UPDATE products SET options = options - 'purchase_mail_note';

BEGIN;

UPDATE products
   SET options = options || jsonb_build_object('purchase_mail_note',
         'Дизайни у Canva доступні за цим посиланням: https://canva.link/ar2skjr5dpopyur')
 WHERE id IN ('plus', 'premium', 'special_class', 'special_grade', 'special_school', 'special_hero');

DO $$
DECLARE
    v_n BIGINT;
BEGIN
    SELECT COUNT(*) INTO v_n FROM products WHERE options ? 'purchase_mail_note';
    IF v_n <> 6 THEN
        RAISE EXCEPTION '31: beklenen 6 paket, bulunan %', v_n;
    END IF;
    RAISE NOTICE '31 ok: % paket', v_n;
END $$;

COMMIT;
