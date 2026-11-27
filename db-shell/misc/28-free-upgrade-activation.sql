-- 28 — Free'den ucretli pakete yukseltmede aktivasyon odeme gunune tasinir (Fatih, 26 Kasim 2026 17:29)
--
-- Sikayet (26 Kasim 13:41): "i opened a free account 1 week before and today i made purchase but activation
--   date is on 19th and i cant change it". Onerimiz (16:48): free etkinlik ucretli pakete yukseltilince
--   aktivasyon tarihi odeme gunune gecer, yukleme ve saklama sureleri o gunden sayilir, misafir erisimi
--   kesilmez. Fatih 17:29: "yes, we can do like this". (24 Kasim: "From free to premium, it is like a new purchase.")
--
-- Ne: apply_event_upgrade, sepetinde upgrade_from = 'free' paket kalemi olan siparisi uygularken etkinlik
--     zaten aktive olmussa (activation_date <= NOW()) activation_date'i bugunun UTC gece yarisina tasir.
--     Host'un sectigi tarihler de boyle saklanir (settings.tsx YYYY-MM-DD, ekranda split('T')[0]).
-- Nasil: Tarihi enforce_event_dates trigger'i yeni paketle yeniden hesaplar (get_event_* upgrade_applied_at
--     yazildiktan sonra yeni paketi okur; ek aylar ve storage_extended_at +30 gun dahil, uyari maili sifirlanir).
--     Trigger aktive olmus etkinlikte tarihi kilitler; admin ucunun (13-admin-activation-date.sql) kullandigi
--     membox.admin_date_override istisnasi yalniz bu UPDATE icin acilir ve hemen eski degerine doner.
--     Hesaplanan tarihler eskisinden erkene dusmez (GREATEST korunur).
--     Henuz baslamamis free etkinlikte (activation_date gelecekte) host tarihi zaten degistirebilir: dokunulmaz.
--     Ucretli paketler arasi yukseltmeler (Mini -> Classic ...) ve sure/yukleme/GB/ek urun siparisleri degismez.
-- Ayrica: fonksiyonun PUBLIC EXECUTE'u kaldirilir. Tek cagiran backend (db_scripts/upgrades.go, sahibi
--     membox_dbusr); PostgREST uzerinden auth/webanon'un /rpc/apply_event_upgrade cagirmasina gerek yok,
--     artik icinde tarih kilidi istisnasi da var.
--
-- Geriye uyumlu: backend/frontend degismez. Var olan etkinliklere dokunmaz (yalniz bundan sonra uygulanan
-- yukseltmeler). Geri alma: 27-event-addons.sql'i tekrar calistir + GRANT EXECUTE ON FUNCTION
-- apply_event_upgrade(uuid) TO PUBLIC.

BEGIN;

CREATE OR REPLACE FUNCTION apply_event_upgrade(p_purchase_uid UUID)
RETURNS UUID
LANGUAGE plpgsql AS $$
DECLARE
    v_event_uid      UUID;
    v_cart_uid       UUID;
    v_applied_at     TIMESTAMPTZ;
    v_items          INT;
    v_has_package    BOOLEAN;
    v_from_free      BOOLEAN;
    v_months         INT;
    v_upload_months  INT;
    v_activation     TIMESTAMPTZ;
    v_active_until   TIMESTAMPTZ;
    v_storage_until  TIMESTAMPTZ;
    v_extended_at    TIMESTAMPTZ;
    v_new_activation TIMESTAMPTZ;
    v_new_active     TIMESTAMPTZ;
    v_new_storage    TIMESTAMPTZ;
    v_prev_override  TEXT;
BEGIN
    SELECT event_uid, cart_uid, upgrade_applied_at
      INTO v_event_uid, v_cart_uid, v_applied_at
      FROM purchases WHERE uid = p_purchase_uid
       FOR UPDATE;
    IF NOT FOUND OR v_event_uid IS NULL THEN
        RAISE EXCEPTION 'NOT_AN_UPGRADE: purchase % is not an event upgrade', p_purchase_uid;
    END IF;
    IF v_applied_at IS NOT NULL THEN
        RETURN v_event_uid;
    END IF;

    -- Bir sipariste ya tek paket kalemi ya da storage/time/upload kalemleri (adetli) olur
    -- (upgrade.go). Ay sayilari ayni turdeki kalemlerin toplami.
    SELECT COUNT(*),
           COALESCE(bool_or(p.options->>'upgrade_kind' = 'package'), FALSE),
           COALESCE(bool_or(p.options->>'upgrade_kind' = 'package' AND p.options->>'upgrade_from' = 'free'), FALSE),
           COALESCE(SUM(CASE WHEN p.options->>'upgrade_kind' = 'time'
                             THEN COALESCE(NULLIF(p.options->>'extra_storage_months', '')::INT, 0) * ci.quantity
                        END), 0)::INT,
           COALESCE(SUM(CASE WHEN p.options->>'upgrade_kind' = 'upload'
                             THEN COALESCE(NULLIF(p.options->>'extra_upload_months', '')::INT, 0) * ci.quantity
                        END), 0)::INT
      INTO v_items, v_has_package, v_from_free, v_months, v_upload_months
      FROM cart_items ci JOIN products p ON p.uid = ci.product_uid
     WHERE ci.cart_uid = v_cart_uid AND p.options ? 'upgrade_kind';
    IF v_items = 0 THEN
        -- Sonradan alinan ek urun siparisi (27): yalniz ek urun kalemleri var, tarih degismez.
        -- Ozellikleri (granted_features) features.go / event_tier.go upgrade_applied_at dolu siparislerden okur.
        IF EXISTS (SELECT 1 FROM cart_items ci JOIN products p ON p.uid = ci.product_uid
                    WHERE ci.cart_uid = v_cart_uid AND p.is_add_on AND NOT p.options ? 'upgrade_kind') THEN
            UPDATE cart_items SET status = 'purchased' WHERE cart_uid = v_cart_uid;
            UPDATE purchases SET upgrade_applied_at = NOW() WHERE uid = p_purchase_uid;
            RETURN v_event_uid;
        END IF;
        RAISE EXCEPTION 'NOT_AN_UPGRADE: purchase % has no upgrade item', p_purchase_uid;
    END IF;

    UPDATE cart_items SET status = 'purchased' WHERE cart_uid = v_cart_uid;
    UPDATE purchases SET upgrade_applied_at = NOW() WHERE uid = p_purchase_uid;

    SELECT activation_date, active_until, storage_until, storage_extended_at
      INTO v_activation, v_active_until, v_storage_until, v_extended_at
      FROM events WHERE uid = v_event_uid
       FOR UPDATE;
    IF v_activation IS NULL OR v_active_until IS NULL OR v_storage_until IS NULL THEN
        RETURN v_event_uid;
    END IF;

    -- 28: free -> ucretli paket, etkinlik zaten basladiysa yeni satin alma gibi bugunden baslar.
    v_new_activation := date_trunc('day', NOW() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC';
    IF v_from_free AND v_activation <= NOW() AND v_new_activation > v_activation THEN
        v_prev_override := current_setting('membox.admin_date_override', true);
        PERFORM set_config('membox.admin_date_override', 'on', true);
        -- enforce_event_dates active_until / storage_until'i yeni paketle hesaplar.
        UPDATE events SET activation_date = v_new_activation
         WHERE uid = v_event_uid
        RETURNING active_until, storage_until INTO v_new_active, v_new_storage;
        PERFORM set_config('membox.admin_date_override', COALESCE(v_prev_override, ''), true);

        IF v_new_active < v_active_until OR v_new_storage < v_storage_until THEN
            UPDATE events
               SET active_until  = GREATEST(v_new_active, v_active_until),
                   storage_until = GREATEST(v_new_storage, v_storage_until)
             WHERE uid = v_event_uid;
        END IF;
        RETURN v_event_uid;
    END IF;

    v_new_active  := v_active_until;
    v_new_storage := v_storage_until;
    IF v_has_package THEN
        -- upgrade_applied_at yukarida yazildi: get_event_* artik yeni paketi okur.
        v_new_active  := GREATEST(v_active_until,
                                  v_activation + make_interval(days => get_event_activation_days(v_event_uid))
                                  + make_interval(months => event_extra_upload_months(v_event_uid)));
        v_new_storage := GREATEST(v_storage_until,
                                  v_new_active
                                  + make_interval(days => get_event_storage_days(v_event_uid))
                                  + CASE WHEN v_extended_at IS NOT NULL THEN INTERVAL '30 days' ELSE INTERVAL '0' END
                                  + make_interval(months => event_extra_storage_months(v_event_uid)));
    ELSE
        SELECT d.new_active, d.new_storage INTO v_new_active, v_new_storage
          FROM upgrade_extra_dates(v_active_until, v_storage_until, v_upload_months, v_months, NOW()) d;
    END IF;

    IF v_new_active IS DISTINCT FROM v_active_until OR v_new_storage IS DISTINCT FROM v_storage_until THEN
        UPDATE events
           SET active_until  = v_new_active,
               storage_until = v_new_storage,
               -- "14 gun icinde silinecek" uyarisi eski tarihe gore gitmis olabilir.
               storage_warning_mail_sent_at = CASE WHEN v_new_storage IS DISTINCT FROM v_storage_until
                                                   THEN NULL ELSE storage_warning_mail_sent_at END
         WHERE uid = v_event_uid;
    END IF;

    RETURN v_event_uid;
END;
$$;

REVOKE EXECUTE ON FUNCTION apply_event_upgrade(uuid) FROM PUBLIC;

DO $$
BEGIN
    IF pg_get_functiondef('apply_event_upgrade(uuid)'::regprocedure) NOT LIKE '%28: free -> ucretli paket%'
       OR pg_get_functiondef('apply_event_upgrade(uuid)'::regprocedure) NOT LIKE '%Sonradan alinan ek urun%'
       OR pg_get_functiondef('apply_event_upgrade(uuid)'::regprocedure) NOT LIKE '%upgrade_extra_dates%' THEN
        RAISE EXCEPTION '28 dogrulama tutmadi, geri aliniyor';
    END IF;
    IF has_function_privilege('webanon', 'apply_event_upgrade(uuid)', 'EXECUTE')
       OR has_function_privilege('auth', 'apply_event_upgrade(uuid)', 'EXECUTE') THEN
        RAISE EXCEPTION '28: auth/webanon hala apply_event_upgrade calistirabiliyor, geri aliniyor';
    END IF;
    IF NOT has_function_privilege(current_user, 'apply_event_upgrade(uuid)', 'EXECUTE') THEN
        RAISE EXCEPTION '28: % apply_event_upgrade calistiramiyor, geri aliniyor', current_user;
    END IF;
    RAISE NOTICE '28 ok';
END;
$$;

COMMIT;
