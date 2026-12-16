-- 37 — Satin alma maili notunun Ingilizcesi (Fatih 15 Aralik 2026 17:53: giden mailler once UK sonra EN)
-- purchase_mail_note (31) Ukraynaca blokta, purchase_mail_note_en Ingilizce blokta yazilir.
-- Yalniz Canva notu olan paketler (ve onlardan kopyalanan musteri paketleri). Tekrar calistirmak guvenli.
-- Geri alma: UPDATE products SET options = options - 'purchase_mail_note_en';

BEGIN;

UPDATE products
   SET options = options || jsonb_build_object('purchase_mail_note_en',
         replace(options->>'purchase_mail_note', 'Дизайни у Canva доступні за цим посиланням',
                                                 'Canva designs are available at this link'))
 WHERE options->>'purchase_mail_note' LIKE 'Дизайни у Canva доступні за цим посиланням%';

DO $$
DECLARE
    v_uk INT;
    v_en INT;
BEGIN
    SELECT COUNT(*) FILTER (WHERE COALESCE(options->>'purchase_mail_note', '') <> ''),
           COUNT(*) FILTER (WHERE COALESCE(options->>'purchase_mail_note_en', '') <> '')
      INTO v_uk, v_en FROM products;
    IF v_uk <> v_en THEN
        RAISE EXCEPTION '37: uk=% en=% esit degil', v_uk, v_en;
    END IF;
    RAISE NOTICE '37 ok: % paket', v_en;
END $$;

COMMIT;
