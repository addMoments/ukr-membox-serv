-- 30 — Paket basina album ve collaborator siniri + "What else is included?" listesi
--      (Fatih 1 Aralik 2026, WhatsApp 11:56 ve 12:03)
--
-- Istek: "We optimized some packages. That's why need some limitations"
--   Mini (id standard)            1 ana album, collaborator yok
--   Classic (id plus)             3 album, 3 collaborator
--   School Mini (id special_class) 5 album (collaborator sayisi verilmedi -> sinirsiz)
-- Digerleri (free, premium, special_grade, special_school, special_hero) sinirsiz kalir.
--
-- Anahtarlar products.options icinde, diger limitler gibi admin > Urunler'den degisir; -1 ya da
-- tanimsiz = sinirsiz:
--   album_count         etkinlikteki silinmemis albumler, General dahil (Mini 1 = yalniz General)
--   collaborator_count  sahibin disindaki yoneticiler (events.admins - 1); kontrol Go'da
--                       (collab.go davet, signup_email.go kabul), cunku admins'e yalniz backend yaziyor
--                       (29-purchase-grants.sql: auth'un events'te admins kolonu yetkisi yok)
--   more_bullets_en/uk  Services & Prices kartindaki "What else is included?" satirlari (satir basina bir madde)
--
-- Album siniri neden BURADA: host albumu PostgREST'e dogrudan POST ediyor (client/albums.ts createAlbum)
-- ve silinmis albumu PATCH {"deleted_at": null} ile geri getirebilir; Go'dan gecmeyen yolu Go koruyamaz
-- (8-trash-quota.sql ile ayni gerekce). General'i acan create_default_album trigger'i (is_default) hic
-- engellenmez. Etkinligin paketi event_core_product_uid ile (yukseltme dahil): Mini'den Classic'e gecen
-- etkinlik 3 albume cikar.
--
-- Hata: PostgREST P0001'i HTTP 400 {"message": "ALBUM_LIMIT_REACHED:<limit>"} olarak doner;
-- frontend onekten tanir ve limiti mesajda gosterir.
--
-- 1 Aralik canli olcum: hicbir etkinlik yeni sinirlarin uzerinde degil (Classic en fazla 2 album ve
-- 1 collaborator, tek Mini etkinligi 1 album, School Mini etkinligi yok). Sinir yalniz yeni eklemeyi durdurur,
-- mevcut albumlere ve collaborator'lara dokunmaz.
--
-- CANLI VERIYE YAZAR: fonksiyon + trigger ve products.options (8 core paket). Tekrar calistirmak guvenli:
-- limitler ayni degere yazilir, liste yalniz henuz yoksa eklenir (admin'in duzenledigi metin ezilmez).
-- Geri alma: DROP TRIGGER albums_package_limit ON albums; ve options'tan album_count / collaborator_count
-- anahtarlarini silmek (options - 'album_count' - 'collaborator_count').

BEGIN;

CREATE OR REPLACE FUNCTION check_album_package_limit()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = public
AS $$
DECLARE
    v_limit NUMERIC;
    v_used  BIGINT;
BEGIN
    -- Yalniz yeni (ya da geri getirilen) album sayilir; silme ve diger duzenlemeler serbest.
    IF TG_OP = 'UPDATE' AND NOT (OLD.deleted_at IS NOT NULL AND NEW.deleted_at IS NULL) THEN
        RETURN NEW;
    END IF;
    IF NEW.deleted_at IS NOT NULL OR NEW.is_default THEN
        RETURN NEW;
    END IF;

    SELECT NULLIF(p.options->>'album_count', '')::NUMERIC
      INTO v_limit
      FROM products p
     WHERE p.uid = event_core_product_uid(NEW.event_uid);

    IF v_limit IS NULL OR v_limit < 0 THEN
        RETURN NEW;
    END IF;

    SELECT COUNT(*) INTO v_used
      FROM albums
     WHERE event_uid = NEW.event_uid
       AND deleted_at IS NULL
       AND uid <> NEW.uid;

    IF v_used + 1 > v_limit THEN
        RAISE EXCEPTION 'ALBUM_LIMIT_REACHED:%', v_limit::INT
            USING HINT = 'The package of this event allows ' || v_limit::INT || ' album(s).';
    END IF;
    RETURN NEW;
END;
$$;

REVOKE ALL ON FUNCTION check_album_package_limit() FROM PUBLIC;

DROP TRIGGER IF EXISTS albums_package_limit ON albums;
CREATE TRIGGER albums_package_limit
    BEFORE INSERT OR UPDATE OF deleted_at ON albums
    FOR EACH ROW EXECUTE FUNCTION check_album_package_limit();

-- Limitler (Fatih 1 Aralik 12:03).
UPDATE products SET options = options || '{"album_count": 1, "collaborator_count": 0}'::jsonb WHERE id = 'standard';
UPDATE products SET options = options || '{"album_count": 3, "collaborator_count": 3}'::jsonb WHERE id = 'plus';
UPDATE products SET options = options || '{"album_count": 5}'::jsonb                           WHERE id = 'special_class';

-- "What else is included?" (Fatih 1 Aralik 11:56). Ucretli core paketlerin hepsinde ayni liste; admin paket
-- basina degistirebilir. Free'de yok (Services & Prices'ta karti gizli).
UPDATE products
   SET options = options || jsonb_build_object(
         'more_bullets_en', E'Unique QR Code & Link\nOriginal Resolution\nWritten Guestbook\nPersonalised Theme\nContent Customization\nCustom QR Code Design\nActivation/Hosting Start of Your Choice\nCopyright With You\nMoney-Back Guarantee',
         'more_bullets_uk', E'Унікальний QR-код і посилання\nОригінальна роздільна здатність\nПисьмова гостьова книга\nПерсоналізована тема\nНалаштування вмісту\nВласний дизайн QR-коду\nПочаток активації та зберігання на ваш вибір\nАвторські права залишаються за вами\nГарантія повернення коштів')
 WHERE is_add_on = FALSE
   AND (options->>'corePackage')::BOOLEAN IS TRUE
   AND id <> 'free'
   AND NOT options ? 'more_bullets_en';

DO $$
DECLARE
    v_bad BIGINT;
BEGIN
    -- Sinirin uzerinde etkinlik kalmamali (1 Aralik olcumu); varsa dur, kimseye dokunmadan geri al.
    SELECT COUNT(*) INTO v_bad
      FROM events e
      JOIN products p ON p.uid = event_core_product_uid(e.uid)
     WHERE e.deleted_at IS NULL
       AND NULLIF(p.options->>'album_count', '')::INT >= 0
       AND (SELECT COUNT(*) FROM albums a WHERE a.event_uid = e.uid AND a.deleted_at IS NULL)
           > (p.options->>'album_count')::INT;
    IF v_bad > 0 THEN
        RAISE EXCEPTION '30: % etkinlik album sinirinin uzerinde', v_bad;
    END IF;
    RAISE NOTICE '30 ok: limitler % paket, liste % paket',
        (SELECT COUNT(*) FROM products WHERE options ? 'album_count'),
        (SELECT COUNT(*) FROM products WHERE options ? 'more_bullets_en');
END $$;

COMMIT;
