-- 36 — Free'den yukselten host aktivasyon tarihini degistirebilir (Fatih 15 Aralik 2026 17:41)
--
-- Istek: "I had a test from Free to Mini. Activation date is today and i cant change it. Since it is a new
--   purchase, activation date should be changable from Free to any package."
--
-- Ne: 28'deki davranis kalir (aktivasyon odeme gunune tasinir, misafir erisimi kesilmez). Ek olarak yukseltmeden
--   sonraki 7 gun host Ayarlar'dan tarihi bugune ya da ileri bir gune alabilir. Ileri tarih secilirse etkinlik
--   yeni satin almadaki gibi o gun baslar (o gune kadar tarih yine degisebilir), sureler o gunden hesaplanir.
-- Neden 7 gun: sinirsiz olsa host paketi bir ay kullanip tarihi ileri alarak bedava sure kazanirdi.
-- Nasil: events.activation_editable_until; apply_event_upgrade yazar, enforce_event_dates okur, Ayarlar sayfasi
--   alani buna gore acar. Kolonu istemci yazamaz (auth'un events UPDATE yetkisi kolon bazli).
-- Ucretli paketler arasi yukseltmeler degismez: aktivasyon ayni kalir.
--
-- Son 7 gunde free'den yukseltilmis etkinliklere de pencere acilir (odeme anindan 7 gun; Fatih'in testi dahil).
-- Tekrar calistirmak guvenli. Sira: once bu dosya, sonra frontend.
-- Geri alma: 28-free-upgrade-activation.sql + 17'deki enforce_event_dates + 32'deki ALTER FUNCTION satirlari;
--   ALTER TABLE events DROP COLUMN activation_editable_until;

BEGIN;

ALTER TABLE events ADD COLUMN IF NOT EXISTS activation_editable_until TIMESTAMPTZ;

CREATE OR REPLACE FUNCTION public.enforce_event_dates() RETURNS trigger
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = public, pg_temp
    AS $$
DECLARE
    v_activation_days INT;
    v_storage_days    INT;
BEGIN
    -- Aktivasyon sonrasi tarih degistirilemez (kullanici icerik yuklemis olabilir). Istisnalar: admin ucunun
    -- transaction icinde actigi ayar ve free'den yukseltmeden sonraki 7 gun (36, activation_editable_until).
    IF OLD.activation_date <= NOW()
       AND COALESCE(current_setting('membox.admin_date_override', true), '') <> 'on'
       AND NEW.activation_date IS DISTINCT FROM OLD.activation_date THEN
        IF OLD.activation_editable_until IS NULL OR OLD.activation_editable_until <= NOW() THEN
            RAISE EXCEPTION 'Cannot modify activation_date after the event has been activated';
        END IF;
        IF NEW.activation_date IS NULL
           OR NEW.activation_date < date_trunc('day', NOW() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' THEN
            RAISE EXCEPTION 'The activation date cannot be in the past';
        END IF;
    END IF;
    -- activation_date degisince hem active_until hem storage_until pakete gore yeniden hesaplanir.
    IF NEW.activation_date IS DISTINCT FROM OLD.activation_date THEN
        v_activation_days := get_event_activation_days(NEW.uid);
        NEW.active_until  := NEW.activation_date + make_interval(days => v_activation_days)
                             + make_interval(months => event_extra_upload_months(NEW.uid));
        v_storage_days    := get_event_storage_days(NEW.uid);
        NEW.storage_until := NEW.active_until + make_interval(days => v_storage_days)
                             + make_interval(months => event_extra_storage_months(NEW.uid));
        -- Tek seferlik depolama uzatmasi kullanildiysa (event.go ExtendStorage, +30 gun) korunur.
        IF NEW.storage_extended_at IS NOT NULL THEN
            NEW.storage_until := NEW.storage_until + interval '30 days';
        END IF;
        -- "Etkinliginiz 14 gun icinde silinecek" uyarisi eski tarihe gore gitmis olabilir.
        IF NEW.storage_until IS DISTINCT FROM OLD.storage_until THEN
            NEW.storage_warning_mail_sent_at := NULL;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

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
    -- 36: host yeni satin almadaki gibi tarihi kendisi secebilsin (7 gun; kilit enforce_event_dates'te).
    IF v_from_free AND v_activation <= NOW() THEN
        UPDATE events SET activation_editable_until = NOW() + INTERVAL '7 days' WHERE uid = v_event_uid;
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
   SET activation_editable_until = x.until
  FROM (SELECT pu.event_uid, MAX(pu.upgrade_applied_at) + INTERVAL '7 days' AS until
          FROM purchases pu
          JOIN cart_items ci ON ci.cart_uid = pu.cart_uid
          JOIN products p ON p.uid = ci.product_uid
         WHERE p.options->>'upgrade_kind' = 'package' AND p.options->>'upgrade_from' = 'free'
           AND pu.upgrade_applied_at > NOW() - INTERVAL '7 days'
         GROUP BY pu.event_uid) x
 WHERE e.uid = x.event_uid AND e.deleted_at IS NULL
   AND e.activation_date <= NOW() AND e.activation_editable_until IS NULL;

DO $$
DECLARE
    v_open INT;
BEGIN
    IF NOT (SELECT prosecdef FROM pg_proc WHERE oid = 'enforce_event_dates()'::regprocedure)
       OR pg_get_functiondef('apply_event_upgrade(uuid)'::regprocedure) NOT LIKE '%activation_editable_until%' THEN
        RAISE EXCEPTION '36 dogrulama tutmadi, geri aliniyor';
    END IF;
    IF has_function_privilege('webanon', 'apply_event_upgrade(uuid)', 'EXECUTE')
       OR has_function_privilege('auth', 'apply_event_upgrade(uuid)', 'EXECUTE')
       OR has_column_privilege('auth', 'events', 'activation_editable_until', 'UPDATE')
       OR has_column_privilege('webanon', 'events', 'activation_editable_until', 'UPDATE') THEN
        RAISE EXCEPTION '36: istemci yetkisi fazla, geri aliniyor';
    END IF;
    SELECT COUNT(*) INTO v_open FROM events WHERE activation_editable_until > NOW();
    RAISE NOTICE '36 ok; penceresi acik etkinlik=%', v_open;
END;
$$;

NOTIFY pgrst, 'reload schema';

COMMIT;
