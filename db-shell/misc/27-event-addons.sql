-- 27 — Sonradan ek urun (add-on) siparisi (Fatih, 20 Kasim 2026 10:44)
--
-- Istek: "Our suggestion: every event, and starting with the digital add-ons ... *Your suggestion is OK* ✅
--   Which add ons? *digital and physical*. Premium already has reklam zone. No need to show it.
--   Free package cant buy add-ons. After upgrade they can buy."
--
-- Model: ek urun siparisi paket yukseltmesi gibi etkinlige baglidir (purchases.event_uid), ama sepetinde
-- upgrade_kind'li kalem yok, yalniz is_add_on urunler (advertorial, audioGuestbook, welcome_board,
-- printedBanner). Odeme dogrulaninca apply_event_upgrade siparisi "uygulandi" isaretler
-- (upgrade_applied_at); tarih degismez. Sepet durumlari (fiziksel urun admin-action/client-action,
-- Nova Poshta irsaliyesi) ardindan Go'daki settleCartItems ile yazilir.
-- Bu dosyaya kadar apply_event_upgrade boyle bir siparisi NOT_AN_UPGRADE ile reddediyordu.
--
-- Degisen tek yer: v_items = 0 dalinda ek urun kalemi varsa siparis isaretlenir ve donulur.
-- Geriye uyumlu: eski backend ek urun siparisi acmaz. SIRA: bu dosya -> backend -> frontend.
-- Geri alma: 19-upload-extension-after-end.sql'deki govdeyle CREATE OR REPLACE.

BEGIN;

CREATE OR REPLACE FUNCTION apply_event_upgrade(p_purchase_uid UUID)
RETURNS UUID
LANGUAGE plpgsql AS $$
DECLARE
    v_event_uid     UUID;
    v_cart_uid      UUID;
    v_applied_at    TIMESTAMPTZ;
    v_items         INT;
    v_has_package   BOOLEAN;
    v_months        INT;
    v_upload_months INT;
    v_activation    TIMESTAMPTZ;
    v_active_until  TIMESTAMPTZ;
    v_storage_until TIMESTAMPTZ;
    v_extended_at   TIMESTAMPTZ;
    v_new_active    TIMESTAMPTZ;
    v_new_storage   TIMESTAMPTZ;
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
           COALESCE(SUM(CASE WHEN p.options->>'upgrade_kind' = 'time'
                             THEN COALESCE(NULLIF(p.options->>'extra_storage_months', '')::INT, 0) * ci.quantity
                        END), 0)::INT,
           COALESCE(SUM(CASE WHEN p.options->>'upgrade_kind' = 'upload'
                             THEN COALESCE(NULLIF(p.options->>'extra_upload_months', '')::INT, 0) * ci.quantity
                        END), 0)::INT
      INTO v_items, v_has_package, v_months, v_upload_months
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

DO $$
BEGIN
    IF pg_get_functiondef('apply_event_upgrade(uuid)'::regprocedure) NOT LIKE '%Sonradan alinan ek urun%'
       OR pg_get_functiondef('apply_event_upgrade(uuid)'::regprocedure) NOT LIKE '%upgrade_extra_dates%' THEN
        RAISE EXCEPTION '27 dogrulama tutmadi, geri aliniyor';
    END IF;
    RAISE NOTICE '27 ok';
END;
$$;

COMMIT;
