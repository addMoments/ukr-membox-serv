package dbscripts

import (
	"errors"
	db "membox-serv/src/db_layer"
	"membox-serv/src/utils"
	"strconv"
	"strings"

	"github.com/huandu/go-sqlbuilder"
)

// Yukleme limitleri (Excel madde 2.17).
//
// Dort limit var; hepsi core paketin products.options alanindan okunur ve admin
// panelinden degistirilebilir. -1 ya da tanimsiz = sinirsiz.
//
//	media_count       — etkinlik basina medya adedi   (eskiden beri var)
//	storage_gb        — etkinlik basina toplam boyut  (yeni)
//	guest_media_count — misafir basina medya adedi    (yeni)
//	guest_storage_gb  — misafir basina toplam boyut   (yeni)
//
// Dort sayacin dordu de yalnizca cope ATILMAMIS medyayi sayar (trashed_at IS NULL).
// Yani host bir fotografi cope atinca kota o an bosalir. Dosyasi S3'e ulasmamis yukleme de
// bir saatten sonra sayilmaz (UploadCountsSQL, upload_receipt.go): yarim kalan denemeler
// misafirin hakkini yemesin.
//
// Neden boyle: kota, host'un galeride gordugu icerigi olcer. Cope atilan medya galeride
// gorunmez; gorunmeyen bir dosya yuzunden "limite takildiniz" demek host'a aciklanamiyordu.
// Ayrica sayaclarin geri kalani (Event_media_count, Event_contributor_count, Has_contributed)
// zaten copu disliyordu; boyut sayaclari tek istisnaydi ve ayni cope iki farkli cevap
// veriyorlardi.
//
// Bunun bedeli ve nasil kapatildigi:
//   * Cope atilan dosya S3'te durmaya devam eder, yani kotadan dusen bayt faturadan dusmez.
//     Host'un copu bosaltmasi icin kalici silme yolu zaten var (DELETE /api/auth/upload/{uid},
//     satiri ve S3 nesnesini birlikte siler; Trash sayfasindaki "kalici sil" onu cagirir).
//   * Cope atip yenisini yukleyip sonra copten geri almak kotayi asmanin yolu olurdu.
//     Geri alma PostgREST uzerinden dogrudan bir PATCH oldugu icin bu kontrol Go'da degil
//     VERITABANINDA durur: uploads_restore_quota trigger'i (db-shell/misc/8-trash-quota.sql)
//     kotayi asacak geri almayi reddeder.

var ErrStorageLimitReached = errors.New("storage limit reached")
var ErrGuestMediaLimitReached = errors.New("guest media limit reached")
var ErrGuestStorageLimitReached = errors.New("guest storage limit reached")

const bytesPerGB = 1024 * 1024 * 1024

// Event_option_number, etkinligin gecerli core paketinin (yukseltme dahil,
// event_core_product_uid) options alanindaki sayisal bir secenegi okur.
// Anahtar yoksa, bos ya da sayiya cevrilemiyorsa "tanimsiz" doner; cagiran taraf
// bunu sinirsiz olarak yorumlar. Boylece eski paketlerde yeni anahtarlar hata uretmez.
// storage_gb sinirliysa satin alinmis ek GB (event_extra_storage_gb) eklenir.
func Event_option_number(eventUID string, key string) (value float64, defined bool, err error) {
	sb := sqlbuilder.NewSelectBuilder()
	sb.Select("p.options->>"+sb.Var(key), "event_extra_storage_gb(e.uid)").From("events e")
	sb.JoinWithOption(sqlbuilder.InnerJoin, "products p", "p.uid = event_core_product_uid(e.uid)")
	sb.Where(
		sb.Equal("e.uid", eventUID),
		sb.IsNull("e.deleted_at"),
	)

	rows, err := db.Query_all(sb)
	if err != nil {
		err = utils.Tag_err("lim1", err)
		return
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		return
	}

	raw := strings.TrimSpace(string(rows[0][0]))
	if raw == "" {
		return
	}

	value, parseErr := strconv.ParseFloat(raw, 64)
	if parseErr != nil {
		return 0, false, nil
	}
	if key == "storage_gb" && value >= 0 {
		extraGB, _ := strconv.ParseFloat(strings.TrimSpace(string(rows[0][1])), 64)
		value += extraGB
	}
	return value, true, nil
}

// Event_storage_bytes, etkinligin copte olmayan medyasinin toplam boyutunu doner.
//
// Yalnizca gercek dosyalar (photo/video/voice) sayilir. Metin kayitlari disarida:
// misafir onlari PostgREST uzerinden dogrudan yaziyor ve size_bytes alanini kendisi
// doldurabilirdi; toplam disinda tutulunca uydurma bir boyutla kotayi sisirmek mumkun degil.
func Event_storage_bytes(eventUID string) (bytes int64, err error) {
	bldr := sqlbuilder.BuildNamed(`
		SELECT COALESCE(SUM(size_bytes), 0)
		FROM uploads
		WHERE event_uid = ${event_uid}
		  AND upload_type IN ('photo', 'video', 'voice')
		  AND trashed_at IS NULL
		  AND `+UploadCountsSQL+`
	`, map[string]interface{}{"event_uid": eventUID})

	res, err := db.Query_one(bldr)
	if err != nil {
		err = utils.Tag_err("lim2", err)
		return
	}
	bytes, _ = strconv.ParseInt(strings.TrimSpace(string(res[0])), 10, 64)
	return
}

// Guest_upload_usage, tek bir misafirin bu etkinlikteki copte olmayan medya adedini ve
// toplam boyutunu doner.
func Guest_upload_usage(eventUID string, clientUID string) (count int, bytes int64, err error) {
	bldr := sqlbuilder.BuildNamed(`
		SELECT COUNT(*), COALESCE(SUM(size_bytes), 0)
		FROM uploads
		WHERE event_uid = ${event_uid}
		  AND client_uid = ${client_uid}
		  AND upload_type IN ('photo', 'video', 'voice')
		  AND trashed_at IS NULL
		  AND `+UploadCountsSQL+`
	`, map[string]interface{}{"event_uid": eventUID, "client_uid": clientUID})

	res, err := db.Query_one(bldr)
	if err != nil {
		err = utils.Tag_err("lim3", err)
		return
	}
	count, _ = strconv.Atoi(strings.TrimSpace(string(res[0])))
	bytes, _ = strconv.ParseInt(strings.TrimSpace(string(res[1])), 10, 64)
	return
}

// Check_upload_limits, bir yukleme partisi kabul edilmeden once dort limiti de kontrol eder.
// newCount yeni dosya adedi, newBytes ise istemcinin bildirdigi toplam boyuttur.
// Limit asilirsa yukaridaki tipli hatalardan biri doner; cagiran taraf hata koduna cevirir.
func Check_upload_limits(eventUID string, clientUID string, newCount int, newBytes int64) error {
	// 1. Etkinlik basina medya adedi (mevcut davranis korunuyor).
	if err := Check_media_limit(eventUID, newCount); err != nil {
		return err
	}

	// 2. Etkinlik basina depolama.
	if limitGB, defined, err := Event_option_number(eventUID, "storage_gb"); err != nil {
		return err
	} else if defined && limitGB >= 0 {
		used, err := Event_storage_bytes(eventUID)
		if err != nil {
			return err
		}
		if used+newBytes > int64(limitGB*bytesPerGB) {
			return ErrStorageLimitReached
		}
	}

	// 3 ve 4. Misafir basina adet ve boyut. Ikisi de tanimsizsa sorgu hic calismaz.
	mediaLimit, mediaDefined, err := Event_option_number(eventUID, "guest_media_count")
	if err != nil {
		return err
	}
	storageLimitGB, storageDefined, err := Event_option_number(eventUID, "guest_storage_gb")
	if err != nil {
		return err
	}
	if (!mediaDefined || mediaLimit < 0) && (!storageDefined || storageLimitGB < 0) {
		return nil
	}

	usedCount, usedBytes, err := Guest_upload_usage(eventUID, clientUID)
	if err != nil {
		return err
	}
	if mediaDefined && mediaLimit >= 0 && float64(usedCount+newCount) > mediaLimit {
		return ErrGuestMediaLimitReached
	}
	if storageDefined && storageLimitGB >= 0 && usedBytes+newBytes > int64(storageLimitGB*bytesPerGB) {
		return ErrGuestStorageLimitReached
	}

	return nil
}

// ErrCollaboratorLimitReached: paketin collaborator siniri dolu (Fatih 1 Aralik 2026: Mini 0, Classic 3).
var ErrCollaboratorLimitReached = errors.New("collaborator limit reached")

// Check_collaborator_limit, etkinlige bir collaborator daha eklenebilir mi bakar. Sinir core paketin
// options.collaborator_count alaninda (30-package-limits.sql; -1 ya da tanimsiz = sinirsiz) ve sahibin
// disindaki yoneticileri sayar (events.admins - 1). userUID bos degilse ve o kullanici zaten yoneticiyse
// hicbir sey eklenmeyecegi icin sinira takilmaz. Davetler saklanmadigi icin kontrol hem davet gonderilirken
// (collab.go) hem davet kabul edilirken (signup_email.go) yapilir: sinir dolmadan gonderilmis eski bir davet
// de dolu etkinlige yonetici ekleyemez.
func Check_collaborator_limit(eventUID string, userUID string) (limit int, err error) {
	value, defined, err := Event_option_number(eventUID, "collaborator_count")
	if err != nil || !defined || value < 0 {
		return -1, err
	}
	limit = int(value)

	bldr := sqlbuilder.BuildNamed(`
		SELECT GREATEST(COALESCE(cardinality(admins), 0) - 1, 0),
		       COALESCE(${user_uid} <> '' AND ${user_uid} = ANY(admins::text[]), FALSE)
		FROM events
		WHERE uid = ${event_uid} AND deleted_at IS NULL
	`, map[string]interface{}{"event_uid": eventUID, "user_uid": userUID})
	res, err := db.Query_one(bldr)
	if err != nil {
		err = utils.Tag_err("lim4", err)
		return
	}
	if string(res[1]) == "t" || string(res[1]) == "true" {
		return
	}
	used, _ := strconv.Atoi(strings.TrimSpace(string(res[0])))
	if used+1 > limit {
		err = ErrCollaboratorLimitReached
	}
	return
}
