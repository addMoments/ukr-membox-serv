package storagecron

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	db "membox-serv/src/db_layer"
	dbscripts "membox-serv/src/db_scripts"
	sendemail "membox-serv/src/send_email"
	"membox-serv/src/utils"
)

// Limit mailleri (Fatih 7 Aralik 2026 listesi madde 2; cevaplar 8 Aralik):
// etkinligin depolama (storage_gb) ya da foto/video adedi (media_count) limitinin %80'i dolunca
// ve limit dolunca etkinligin SAHIBINE (events.admins[1]) bir kez mail gider.
//
// Ne zaman bakilir:
//   - LimitMailInterval'da bir: son limitMailRecentWindow icinde yukleme alan etkinlikler
//     (kullanim yalnizca yuklemeyle artar; copten geri alma da kotaya takilir).
//   - Bir yukleme limit yuzunden reddedilince hemen o etkinlik (LimitReached): depolamada son
//     dosya sigmayinca kullanim %100'e hic ulasmayabilir, ama misafir artik yukleyemiyor.
//
// Tekrar etmez: gonderilen her mail events.limit_mails'e "<metric>_<level>" anahtariyla o anki
// limitle yazilir (35-limit-mails.sql). Limit degisirse (yukseltme, ek GB) esik yeniden gecilince
// mail yeniden gider. %100 maili giderse ayni limit icin %80 maili artik gitmez.
// Sayimlar yukleme kontrolundekiyle ayni (db_scripts/limits.go, Event_media_count): copte olmayan,
// UploadCountsSQL'e uyan satirlar; adet yalniz foto+video, boyut foto+video+ses.

const (
	LimitMailInterval      = 10 * time.Minute
	limitMailRecentWindow  = "3 hours"
	limitMailWarnRatio     = 0.8
	limitMetricStorage     = "storage"
	limitMetricMedia       = "media"
	limitLevelWarn         = 80
	limitLevelFull         = 100
	limitMailSettingsKeyFm = "%s_%d"
)

// limitMailMutex: periyodik tarama ile reddedilen yuklemenin tetikledigi kontrol ayni etkinlige
// ayni anda iki mail gondermesin.
var limitMailMutex sync.Mutex

type limitMailEvent struct {
	UID          string
	Name         string
	OwnerMail    string
	IsFree       bool
	MediaLimit   float64 // < 0 = sinirsiz
	StorageGB    float64 // < 0 = sinirsiz (ek GB dahil)
	MediaUsed    int64
	StorageBytes int64
	Sent         map[string]limitMailRecord
}

type limitMailRecord struct {
	At    time.Time `json:"at"`
	Limit float64   `json:"limit"`
}

// LimitMailDecision: bir etkinlik icin gonderilecek tek mail.
type limitMailDecision struct {
	Metric string
	Level  int
	Limit  float64
}

// RunLimitMails, son yukleme alan etkinlikleri tarar. Gonderilen mail sayisini doner.
func RunLimitMails(dryRun bool) (int, error) {
	return runLimitMails(dryRun, "", "")
}

// LimitReached, bir yukleme etkinligin limiti yuzunden reddedilince cagrilir (metric: "storage"
// ya da "media"). Arka planda calisir; yuklemeyi bekletmez.
func LimitReached(eventUID string, metric string) {
	go func() {
		if _, err := runLimitMails(false, eventUID, metric); err != nil {
			fmt.Printf("[limit_mail] event=%s check after rejected upload failed: %v\n", eventUID, err)
		}
	}()
}

func runLimitMails(dryRun bool, eventUID string, rejectedMetric string) (int, error) {
	limitMailMutex.Lock()
	defer limitMailMutex.Unlock()

	events, err := fetchLimitMailEvents(eventUID)
	if err != nil {
		return 0, err
	}
	demo, err := dbscripts.Demo_event_uids()
	if err != nil {
		return 0, err
	}
	isDemo := map[string]bool{}
	for _, uid := range demo {
		isDemo[uid] = true
	}

	sent := 0
	for _, ev := range events {
		if isDemo[ev.UID] {
			continue
		}
		rejected := ""
		if ev.UID == eventUID {
			rejected = rejectedMetric
		}
		for _, d := range decideLimitMails(ev, rejected) {
			if ev.OwnerMail == "" {
				fmt.Printf("[limit_mail] event=%s has no owner mail, skipping %s_%d\n", ev.UID, d.Metric, d.Level)
				continue
			}
			if dryRun {
				fmt.Printf("[limit_mail][DRY] would mail event=%s %s_%d to=%s\n", ev.UID, d.Metric, d.Level, ev.OwnerMail)
				sent++
				continue
			}
			if err := sendLimitMail(ev, d); err != nil {
				fmt.Printf("[limit_mail] mail failed event=%s %s_%d err=%v (will retry next run)\n", ev.UID, d.Metric, d.Level, err)
				continue
			}
			if err := markLimitMailSent(ev.UID, d); err != nil {
				fmt.Printf("[limit_mail] WARN mail sent but flag update failed event=%s %s_%d err=%v\n", ev.UID, d.Metric, d.Level, err)
			}
			fmt.Printf("[limit_mail] sent event=%s %s_%d to owner\n", ev.UID, d.Metric, d.Level)
			sent++
		}
	}
	return sent, nil
}

// decideLimitMails: etkinlik icin bu turda gidecek mailler (metrik basina en fazla bir).
func decideLimitMails(ev limitMailEvent, rejectedMetric string) []limitMailDecision {
	out := []limitMailDecision{}
	check := func(metric string, limit float64, used float64) {
		if limit < 0 {
			return
		}
		level := 0
		switch {
		case used >= limit || rejectedMetric == metric:
			level = limitLevelFull
		case used >= limit*limitMailWarnRatio:
			level = limitLevelWarn
		default:
			return
		}
		if alreadySent(ev.Sent, metric, limitLevelFull, limit) {
			return
		}
		if level == limitLevelWarn && alreadySent(ev.Sent, metric, limitLevelWarn, limit) {
			return
		}
		out = append(out, limitMailDecision{Metric: metric, Level: level, Limit: limit})
	}
	check(limitMetricStorage, ev.StorageGB, float64(ev.StorageBytes)/bytesPerGB)
	check(limitMetricMedia, ev.MediaLimit, float64(ev.MediaUsed))
	return out
}

func alreadySent(sent map[string]limitMailRecord, metric string, level int, limit float64) bool {
	rec, ok := sent[fmt.Sprintf(limitMailSettingsKeyFm, metric, level)]
	return ok && rec.Limit == limit
}

const bytesPerGB = 1024 * 1024 * 1024

func fetchLimitMailEvents(eventUID string) ([]limitMailEvent, error) {
	filter := `e.uid IN (SELECT DISTINCT event_uid FROM uploads WHERE created_at > LOCALTIMESTAMP - INTERVAL '` + limitMailRecentWindow + `')`
	args := []interface{}{}
	if eventUID != "" {
		filter = `e.uid = $1`
		args = append(args, eventUID)
	}
	rows, err := db.Db().Query(`
		SELECT e.uid::text,
		       COALESCE(e.name, ''),
		       COALESCE(u.mail, ''),
		       COALESCE(p.id = 'free', FALSE),
		       COALESCE(NULLIF(TRIM(p.options->>'media_count'), ''), '-1'),
		       COALESCE(NULLIF(TRIM(p.options->>'storage_gb'), ''), '-1'),
		       COALESCE(event_extra_storage_gb(e.uid), 0)::text,
		       (SELECT COUNT(*) FROM uploads up
		         WHERE up.event_uid = e.uid AND up.upload_type IN ('photo', 'video')
		           AND up.trashed_at IS NULL AND `+dbscripts.UploadCountsSQL+`),
		       (SELECT COALESCE(SUM(up.size_bytes), 0) FROM uploads up
		         WHERE up.event_uid = e.uid AND up.upload_type IN ('photo', 'video', 'voice')
		           AND up.trashed_at IS NULL AND `+dbscripts.UploadCountsSQL+`),
		       COALESCE(e.limit_mails, '{}'::jsonb)
		  FROM events e
		  JOIN products p ON p.uid = event_core_product_uid(e.uid)
		  LEFT JOIN users u ON u.uid = e.admins[1]
		 WHERE e.deleted_at IS NULL AND `+filter, args...)
	if err != nil {
		return nil, utils.Tag_err("lm1", err)
	}
	defer rows.Close()

	out := []limitMailEvent{}
	for rows.Next() {
		var ev limitMailEvent
		var mediaRaw, storageRaw, extraRaw string
		var sentRaw []byte
		if err := rows.Scan(&ev.UID, &ev.Name, &ev.OwnerMail, &ev.IsFree, &mediaRaw, &storageRaw, &extraRaw,
			&ev.MediaUsed, &ev.StorageBytes, &sentRaw); err != nil {
			return nil, utils.Tag_err("lm2", err)
		}
		ev.MediaLimit = parseLimit(mediaRaw)
		ev.StorageGB = parseLimit(storageRaw)
		if ev.StorageGB >= 0 {
			extra, _ := strconv.ParseFloat(strings.TrimSpace(extraRaw), 64)
			ev.StorageGB += extra
		}
		ev.Sent = map[string]limitMailRecord{}
		_ = json.Unmarshal(sentRaw, &ev.Sent)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// parseLimit: sayi degilse ya da negatifse sinirsiz (-1); yukleme kontrolundeki yorumla ayni.
func parseLimit(raw string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || v < 0 {
		return -1
	}
	return v
}

func markLimitMailSent(eventUID string, d limitMailDecision) error {
	rec := map[string]interface{}{"at": time.Now().UTC(), "limit": d.Limit}
	if d.Level == limitLevelFull {
		// %100 gittiyse ayni limit icin %80 de gitmis sayilir (sonradan %80 maili gelmesin).
		warnKey := fmt.Sprintf(limitMailSettingsKeyFm, d.Metric, limitLevelWarn)
		fullKey := fmt.Sprintf(limitMailSettingsKeyFm, d.Metric, limitLevelFull)
		val, _ := json.Marshal(map[string]interface{}{warnKey: rec, fullKey: rec})
		_, err := db.Db().Exec(`UPDATE events SET limit_mails = COALESCE(limit_mails, '{}'::jsonb) || $2::jsonb WHERE uid = $1`,
			eventUID, string(val))
		return err
	}
	val, _ := json.Marshal(map[string]interface{}{fmt.Sprintf(limitMailSettingsKeyFm, d.Metric, d.Level): rec})
	_, err := db.Db().Exec(`UPDATE events SET limit_mails = COALESCE(limit_mails, '{}'::jsonb) || $2::jsonb WHERE uid = $1`,
		eventUID, string(val))
	return err
}

// Limit mailleri iki dilli (Fatih 8 Aralik 2026: "first Uk and then EN, so there wont be confusion"): konu
// "UK / EN", govdede once Ukraynaca blok, ince cizgi, sonra Ingilizce blok. Ukraynaca ceviri bizim; Fatih
// duzeltme gonderirse yalniz buradaki metinler degisir.
type limitMailLang struct {
	gb          string // "GB" / "ГБ"
	of          string // "4 GB of 5 GB" / "4 ГБ з 5 ГБ"
	media       string // "%d of %d photos and videos"
	storage80   [3]string
	storageFull [3]string
	storageNear [3]string // reddedilen yukleme: son dosya sigmadi, kullanim %100'un altinda
	media80     [3]string
	mediaFull   [3]string
	freeAction  string
	freeButton  string
	paidAction  string
	paidButton  string
	linkHint    string
}

// Her [3]string: konu, baslik, metin. Konu ve metinde %s etkinlik adi, metinde ikinci %s kullanim.
var limitMailUK = limitMailLang{
	gb:    "ГБ",
	of:    "%s з %s",
	media: "%d з %d фото та відео",
	storage80: [3]string{`Ваша подія "%s" використала 80%% місця`, "Місце для Вашої події майже закінчилося",
		`Ваша подія "%s" використала <b>%s</b> місця. Коли місце закінчиться, гості не зможуть завантажувати нові фото та відео.`},
	storageFull: [3]string{`У Вашої події "%s" закінчилося місце`, "Місце для Вашої події закінчилося",
		`Ваша подія "%s" досягла ліміту місця (<b>%s</b>). Гості більше не можуть завантажувати нові фото та відео.`},
	storageNear: [3]string{`У Вашої події "%s" закінчилося місце`, "Місце для Вашої події закінчилося",
		`Місце для Вашої події "%s" майже закінчилося (використано <b>%s</b>), і файл гостя вже не вмістився. Гості можуть не мати змоги завантажити більше фото чи відео.`},
	media80: [3]string{`Ваша подія "%s" використала 80%% ліміту фото та відео`, "Ваша подія майже заповнена",
		`У Вашій події "%s" вже <b>%s</b>. Коли ліміт буде досягнуто, гості не зможуть завантажувати нові фото та відео.`},
	mediaFull: [3]string{`Ваша подія "%s" досягла ліміту фото та відео`, "Ваша подія заповнена",
		`Ваша подія "%s" досягла ліміту (<b>%s</b>). Гості більше не можуть завантажувати нові фото та відео.`},
	freeAction: "Покращте пакет, щоб і далі збирати фото та відео. Ваше посилання, QR-код і фото залишаться без змін.",
	freeButton: "Покращити пакет",
	paidAction: "Ви можете покращити пакет або додати місце на сторінці події.",
	paidButton: "Відкрити подію",
	linkHint:   "Якщо кнопка не працює, скопіюйте це посилання та вставте його в браузер:<br>",
}

var limitMailEN = limitMailLang{
	gb:    "GB",
	of:    "%s of %s",
	media: "%d of %d photos and videos",
	storage80: [3]string{`Your event "%s" has used 80%% of its storage`, "Your event storage is almost full",
		`Your event "%s" has used <b>%s</b> of its storage. When it is full, guests won't be able to upload new photos or videos.`},
	storageFull: [3]string{`Your event "%s" is out of storage`, "Your event storage is full",
		`Your event "%s" has reached its storage limit (<b>%s</b>). Guests can no longer upload new photos or videos.`},
	storageNear: [3]string{`Your event "%s" is out of storage`, "Your event storage is full",
		`Your event "%s" is almost out of storage (<b>%s</b> used) and a guest's upload no longer fit. Guests may not be able to upload more photos or videos.`},
	media80: [3]string{`Your event "%s" has used 80%% of its photo and video limit`, "Your event is almost full",
		`Your event "%s" has <b>%s</b>. When the limit is reached, guests won't be able to upload new photos or videos.`},
	mediaFull: [3]string{`Your event "%s" has reached its photo and video limit`, "Your event is full",
		`Your event "%s" has reached its limit (<b>%s</b>). Guests can no longer upload new photos or videos.`},
	freeAction: "Upgrade your package to keep collecting photos and videos. Your link, QR code and photos stay the same.",
	freeButton: "Upgrade your package",
	paidAction: "You can upgrade your package or add more storage from your event page.",
	paidButton: "Open your event",
	linkHint:   "If the button doesn't work, copy and paste this link into your browser:<br>",
}

// formatGB: 20 -> "20 GB", 16.25 -> "16.3 GB" (Ukraynaca "16,3 ГБ").
func formatGB(gb float64, lang limitMailLang) string {
	if gb == float64(int64(gb)) {
		return fmt.Sprintf("%d %s", int64(gb), lang.gb)
	}
	n := fmt.Sprintf("%.1f", gb)
	if lang.gb == limitMailUK.gb {
		n = strings.Replace(n, ".", ",", 1)
	}
	return n + " " + lang.gb
}

// limitMailContent: bir dildeki konu, baslik ve kullanim metni.
func limitMailContent(ev limitMailEvent, d limitMailDecision, lang limitMailLang) (subject string, header string, text string) {
	name := html.EscapeString(ev.Name)
	var tpl [3]string
	var usage string
	if d.Metric == limitMetricStorage {
		used := float64(ev.StorageBytes) / bytesPerGB
		if used > d.Limit {
			used = d.Limit
		}
		usage = fmt.Sprintf(lang.of, formatGB(used, lang), formatGB(d.Limit, lang))
		switch {
		case d.Level == limitLevelFull && used < d.Limit:
			tpl = lang.storageNear
		case d.Level == limitLevelFull:
			tpl = lang.storageFull
		default:
			tpl = lang.storage80
		}
	} else {
		usedMedia := ev.MediaUsed
		if usedMedia > int64(d.Limit) {
			usedMedia = int64(d.Limit)
		}
		usage = fmt.Sprintf(lang.media, usedMedia, int64(d.Limit))
		if d.Level == limitLevelFull {
			tpl = lang.mediaFull
		} else {
			tpl = lang.media80
		}
	}
	return fmt.Sprintf(tpl[0], ev.Name), tpl[1], fmt.Sprintf(tpl[2], name, usage)
}

func sendLimitMail(ev limitMailEvent, d limitMailDecision) error {
	packedUID, err := utils.UUID.PackUUID(ev.UID)
	if err != nil {
		return utils.Tag_err("lm_pack", err)
	}

	url := fmt.Sprintf("%s/event/%s", frontendBaseURL(), packedUID)
	upgradeLine := false
	if ev.IsFree {
		url += "/upgrade"
	} else {
		// Ozel musteri paketlerinde yukseltme yok (Fatih 8 Aralik 2026): yukseltme cumlesi yalniz satilabilen
		// bir yukseltme (paket, ek GB, ek sure) varsa yazilir, yoksa yalniz etkinligi acan dugme kalir.
		_, upgradeOptions, upErr := dbscripts.Event_upgrade_options(ev.UID)
		if upErr != nil {
			return utils.Tag_err("lm_upg", upErr)
		}
		upgradeLine = len(upgradeOptions) > 0
	}

	block := func(lang limitMailLang) (subject string, header string, paragraphs []string) {
		subject, header, text := limitMailContent(ev, d, lang)
		paragraphs = []string{text}
		if ev.IsFree {
			paragraphs = append(paragraphs, lang.freeAction, sendemail.Button(url, lang.freeButton))
		} else {
			if upgradeLine {
				paragraphs = append(paragraphs, lang.paidAction)
			}
			paragraphs = append(paragraphs, sendemail.Button(url, lang.paidButton))
		}
		paragraphs = append(paragraphs, lang.linkHint+url)
		return subject, header, paragraphs
	}
	subjectUK, headerUK, bodyUK := block(limitMailUK)
	subjectEN, headerEN, bodyEN := block(limitMailEN)

	// Sablonun tek basligi Ukraynaca; Ingilizce baslik cizginin altinda ayni boyda yazilir.
	// Baslik ilk Ingilizce paragrafla ayni parcada: araya "<br><br>" girip bosluk Ukraynaca bloktan buyuk olmasin.
	bodyEN[0] = `<hr style="border:none;border-top:1px solid #e3e3e3;margin:8px 0 28px;">` +
		`<div style="font-size:24px;line-height:28px;font-weight:500;color:#212529;margin-bottom:20px;">` + headerEN + `</div>` +
		bodyEN[0]
	body := append(bodyUK, bodyEN...)

	return limitMailSend([]string{ev.OwnerMail}, subjectUK+" / "+subjectEN, func(w io.WriteCloser) {
		sendemail.Write_html(w, headerUK, body)
	})
}

// limitMailSend: gonderim (testte yakalanabilsin diye degisken). Kopya noreply Gonderilenler'e de duser (madde 2.2).
var limitMailSend = func(to []string, subject string, write func(io.WriteCloser)) error {
	return sendemail.Info_mail.SendAndKeepCopy(to, subject, write, nil)
}
