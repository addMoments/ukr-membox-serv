package storagecron

import (
	"fmt"
	"html"
	"io"
	"strings"
	"time"

	db "membox-serv/src/db_layer"
	dbscripts "membox-serv/src/db_scripts"
	"membox-serv/src/env"
	sendemail "membox-serv/src/send_email"
	"membox-serv/src/utils"

	"github.com/huandu/go-sqlbuilder"
)

// frontendBaseURL, mail butonundan acilacak FE event sayfasinin kok URL'i.
// Dev modunda lokal FE'ye, prod modunda canli domain'e isaret eder. Ayni pattern
// password_reset.go icinde de kullaniliyor.
func frontendBaseURL() string {
	if env.Is_live() {
		return "https://addmoments.com.ua"
	}
	return "http://localhost:3000"
}

// warnCandidate, uyari mailinin atilacagi bir adayi temsil eder.
type warnCandidate struct {
	UID          string
	Name         string
	StorageUntil time.Time
	AdminMails   []string
	IsFree       bool
}

// Free paket (7 gun, musteri 19 Kasim) T-14'te hemen ilk gun uyarilirdi; ona silmeden 2 gun once,
// yukseltme linkiyle gider. Ucretsiz uzatma hic yok (Fatih 8 Aralik 2026).
const freeWarnDays = 2

// sendWarningMails, T-14 esiginde olan eventleri bulur ve host'lara uyari maili
// gonderir. Idempotent: storage_warning_mail_sent_at IS NULL filtresi sayesinde
// her event icin yalnizca bir kez tetiklenir.
//
// Geri donuş: count = basariyla mail atilan event sayisi, failures = mail veya
// flag update'i basarisiz olan event UID'leri.
func sendWarningMails(dryRun bool) (int, []string, error) {
	candidates, err := fetchWarnCandidates()
	if err != nil {
		return 0, nil, err
	}

	count := 0
	failures := []string{}

	for _, c := range candidates {
		if len(c.AdminMails) == 0 {
			fmt.Printf("[storage_cron] event=%s has no admin mails, skipping (state untouched)\n", c.UID)
			continue
		}

		if dryRun {
			fmt.Printf("[storage_cron][DRY] would mail event=%s name=%q to=%v storage_until=%s\n",
				c.UID, c.Name, c.AdminMails, c.StorageUntil.UTC().Format(time.RFC3339))
			count++
			continue
		}

		if err := sendOneWarning(c); err != nil {
			fmt.Printf("[storage_cron] mail send failed event=%s err=%v (will retry next run)\n", c.UID, err)
			failures = append(failures, c.UID)
			continue
		}

		if err := markWarnSent(c.UID); err != nil {
			// Mail gitti ama flag yazilamadi. Bir sonraki cycle'da tekrar
			// mail gidebilir (rare). Logla, basariyi say.
			fmt.Printf("[storage_cron] WARN mail sent but flag update failed event=%s err=%v\n", c.UID, err)
		}
		count++
	}

	return count, failures, nil
}

func fetchWarnCandidates() ([]warnCandidate, error) {
	bldr := sqlbuilder.BuildNamed(`
		SELECT
			e.uid::text,
			e.name,
			e.storage_until,
			COALESCE(
				string_agg(u.mail, ',') FILTER (WHERE u.mail IS NOT NULL AND u.mail <> ''),
				''
			) AS admin_mails,
			COALESCE(cp.id = ${free_id}, FALSE) AS is_free
		FROM events e
		LEFT JOIN users u ON u.uid = ANY(e.admins)
		LEFT JOIN products cp ON cp.uid = event_core_product_uid(e.uid)
		WHERE e.deleted_at                   IS NULL
		  AND e.storage_until                IS NOT NULL
		  AND e.storage_warning_mail_sent_at IS NULL
		  AND e.storage_until > NOW()
		  AND (e.storage_until - CASE WHEN cp.id = ${free_id}
		                              THEN make_interval(days => ${free_days})
		                              ELSE interval '14 days' END) <= NOW()
		GROUP BY e.uid, e.name, e.storage_until, cp.id
	`, map[string]interface{}{"free_id": "free", "free_days": freeWarnDays})

	rows, err := db.Query_all(bldr)
	if err != nil {
		return nil, utils.Tag_err("warn_q1", err)
	}

	out := make([]warnCandidate, 0, len(rows))
	for _, row := range rows {
		c := warnCandidate{
			UID:  string(row[0]),
			Name: string(row[1]),
		}

		if len(row[2]) > 0 {
			t, err := time.Parse(time.RFC3339, string(row[2]))
			if err != nil {
				// Postgres bazen 'YYYY-MM-DD HH:MM:SS+TZ' formatinda doner;
				// fallback olarak alternatif layout'u dene.
				t, err = time.Parse("2006-01-02 15:04:05.999999-07", string(row[2]))
				if err != nil {
					return nil, utils.Tag_err("warn_q2_parse_storage_until", err)
				}
			}
			c.StorageUntil = t
		}

		if mails := strings.TrimSpace(string(row[3])); mails != "" {
			parts := strings.Split(mails, ",")
			for _, p := range parts {
				p = strings.TrimSpace(p)
				if p != "" {
					c.AdminMails = append(c.AdminMails, p)
				}
			}
		}

		c.IsFree = string(row[4]) == "t" || string(row[4]) == "true"

		out = append(out, c)
	}

	return out, nil
}

func sendOneWarning(c warnCandidate) error {
	packedUID, err := utils.UUID.PackUUID(c.UID)
	if err != nil {
		return utils.Tag_err("warn_pack", err)
	}

	expDate := c.StorageUntil.UTC().Format("2006-01-02")

	name := html.EscapeString(c.Name)

	if c.IsFree {
		upgradeURL := fmt.Sprintf("%s/event/%s/upgrade", frontendBaseURL(), packedUID)
		lastDay := c.StorageUntil.Add(-time.Second).UTC().Format("2006-01-02")
		subject := fmt.Sprintf("Вашу безкоштовну подію буде видалено через %d дні / Your free event will be deleted in %d days", freeWarnDays, freeWarnDays)
		return warnMailSend(c.AdminMails, subject, func(w io.WriteCloser) {
			sendemail.Write_html_uk_en(w, "Термін дії Вашої безкоштовної події закінчується", []string{
				fmt.Sprintf(`Вашу безкоштовну подію "%s" буде остаточно видалено <b>%s</b>. Після цієї дати всі фото, відео та інші матеріали буде видалено.`, name, expDate),
				fmt.Sprintf("Ви можете покращити пакет до <b>%s</b> включно. Ваше посилання, QR-код і фото залишаться без змін.", lastDay),
				sendemail.Button(upgradeURL, "Покращити пакет"),
				sendemail.LinkHintUK(upgradeURL),
			}, "Your free event is about to expire", []string{
				fmt.Sprintf(`Your free event "%s" will be permanently deleted on <b>%s</b>. After this date, all photos, videos and content will be removed.`, name, expDate),
				fmt.Sprintf("You can upgrade it until <b>%s</b>. Your link, QR code and photos stay the same.", lastDay),
				sendemail.Button(upgradeURL, "Upgrade your package"),
				sendemail.LinkHintEN(upgradeURL),
			})
		})
	}
	// Ucretsiz "1 ay uzat" kalkti (Fatih 8 Aralik 2026). Etkinligin satilabilen bir yukseltmesi varsa (paket ya da
	// ek galeri suresi) buton yukseltme sayfasina gider; ozel musteri paketlerinde yukseltme yok, etkinlik acilir.
	_, upgradeOptions, err := dbscripts.Event_upgrade_options(c.UID)
	if err != nil {
		return utils.Tag_err("warn_upg", err)
	}
	buttonURL := fmt.Sprintf("%s/event/%s", frontendBaseURL(), packedUID)
	buttonUK, buttonEN := "Відкрити подію", "Open your event"
	keepUK := "Будь ласка, завантажте фото та відео, які хочете зберегти, до цієї дати."
	keepEN := "Please download the photos and videos you want to keep before this date."
	if len(upgradeOptions) > 0 {
		buttonURL += "/upgrade"
		buttonUK, buttonEN = "Переглянути варіанти", "See upgrade options"
		keepUK = "Щоб зберегти подію довше, покращте пакет до цієї дати. Або завантажте фото та відео, які хочете зберегти."
		keepEN = "To keep your event longer, you can upgrade it before this date. " +
			"Or download the photos and videos you want to keep."
	}

	subject := "Вашу подію буде видалено через 14 днів / Your event will be deleted in 14 days"
	return warnMailSend(c.AdminMails, subject, func(w io.WriteCloser) {
		sendemail.Write_html_uk_en(w, "Термін зберігання Вашої події закінчується", []string{
			fmt.Sprintf(`Вашу подію "%s" буде остаточно видалено <b>%s</b>. Після цієї дати всі фото, відео та інші матеріали буде видалено.`, name, expDate),
			keepUK,
			sendemail.Button(buttonURL, buttonUK),
			sendemail.LinkHintUK(buttonURL),
		}, "Your event storage is about to expire", []string{
			fmt.Sprintf(`Your event "%s" will be permanently deleted on <b>%s</b>. After this date, all photos, videos and content will be removed.`, name, expDate),
			keepEN,
			sendemail.Button(buttonURL, buttonEN),
			sendemail.LinkHintEN(buttonURL),
		})
	})
}

// warnMailSend: gonderim (testte yakalanabilsin diye degisken). Kopya noreply Gonderilenler'e de duser (madde 2.2).
var warnMailSend = func(to []string, subject string, write func(io.WriteCloser)) error {
	return sendemail.Info_mail.SendAndKeepCopy(to, subject, write, nil)
}

func markWarnSent(eventUID string) error {
	bldr := sqlbuilder.BuildNamed(`
		UPDATE events
		SET storage_warning_mail_sent_at = NOW()
		WHERE uid = ${uid}
		  AND storage_warning_mail_sent_at IS NULL
	`, map[string]interface{}{"uid": eventUID})

	return db.Exec(bldr)
}
