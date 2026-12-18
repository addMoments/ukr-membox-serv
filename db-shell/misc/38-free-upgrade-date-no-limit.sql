-- 38 — Free'den yukseltmede aktivasyon tarihi sinirsiz degistirilebilir (Fatih 17 Aralik 2026 15:37)
--
-- Istek: "can we remove this 7 day limit? Is it a new purchase at the end of day. we can make it without limit.
--   They can change when they want."
--
-- Ne: 36'daki 7 gunluk pencere kalkar. Free'den ucretli pakete gecen etkinlikte host tarihi her zaman bugune ya da
--   ileri bir gune alabilir (gecmis gun yine olmaz); sureler secilen gunden hesaplanir. Ucretli paketler arasi
--   yukseltmeler degismez (tarih sabit).
-- Nasil: activation_editable_until = 'infinity'. enforce_event_dates degismez (infinity > NOW() hep dogru);
--   apply_event_upgrade bunu yazar; daha once free'den yukseltilmis tum etkinliklere de acilir.
-- Tekrar calistirmak guvenli. Sira: once bu dosya, sonra frontend.
-- Geri alma: 36-free-upgrade-date-choice.sql'deki apply_event_upgrade +
--   UPDATE events SET activation_editable_until = NULL WHERE activation_editable_until = 'infinity';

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
    -- 36/38: host yeni satin almadaki gibi tarihi kendisi secebilsin (sinirsiz; kilit enforce_event_dates'te).
    IF v_from_free AND v_activation <= NOW() THEN
        UPDATE events SET activation_editable_until = 'infinity' WHERE uid = v_event_uid;
    END IF;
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

UPDATE events e
   SET activation_editable_until = 'infinity'
 WHERE e.deleted_at IS NULL
   AND e.activation_editable_until IS DISTINCT FROM 'infinity'
   AND EXISTS (SELECT 1 FROM purchases pu
                 JOIN cart_items ci ON ci.cart_uid = pu.cart_uid
                 JOIN products p ON p.uid = ci.product_uid
                WHERE pu.event_uid = e.uid AND pu.upgrade_applied_at IS NOT NULL
                  AND p.options->>'upgrade_kind' = 'package' AND p.options->>'upgrade_from' = 'free');

DO $$
DECLARE
    v_open INT;
BEGIN
    IF pg_get_functiondef('apply_event_upgrade(uuid)'::regprocedure) NOT LIKE '%activation_editable_until = ''infinity''%'
       OR pg_get_functiondef('apply_event_upgrade(uuid)'::regprocedure) LIKE '%7 days%' THEN
        RAISE EXCEPTION '38 dogrulama tutmadi, geri aliniyor';
    END IF;
    IF has_function_privilege('webanon', 'apply_event_upgrade(uuid)', 'EXECUTE')
       OR has_function_privilege('auth', 'apply_event_upgrade(uuid)', 'EXECUTE')
       OR has_column_privilege('auth', 'events', 'activation_editable_until', 'UPDATE')
       OR has_column_privilege('webanon', 'events', 'activation_editable_until', 'UPDATE') THEN
        RAISE EXCEPTION '38: istemci yetkisi fazla, geri aliniyor';
    END IF;
    SELECT COUNT(*) INTO v_open FROM events WHERE activation_editable_until = 'infinity';
    RAISE NOTICE '38 ok; tarihi acik etkinlik=%', v_open;
END;
$$;

COMMIT;
