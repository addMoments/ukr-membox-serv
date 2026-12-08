package routes

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"membox-serv/src/auth"
	db "membox-serv/src/db_layer"
	dbscripts "membox-serv/src/db_scripts"
	eventcleanup "membox-serv/src/event_cleanup"
	networkutils "membox-serv/src/network_utils"
	s3wrap "membox-serv/src/s3-wrap"
	storagecron "membox-serv/src/storage_cron"
	uploadreceipt "membox-serv/src/upload_receipt"
	"membox-serv/src/utils"
	"net/http"
	"path"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/huandu/go-sqlbuilder"
)

type upload_routes_typ struct{}

var UploadRoutes upload_routes_typ

type presignRes struct {
	UpUrl    string `json:"upUrl"`
	FilePath string `json:"filePath"`
}

var utypes = []string{"photo", "video", "voice"}

func presignMany(clientFileNames []string, pathF func(string) string) (payload map[string]presignRes, err error) {
	payload = make(map[string]presignRes)
	reqData := clientFileNames
	s3serv := s3wrap.Public_s3

	for i := 0; i < len(reqData); i++ {
		curr := presignRes{}

		fpath := pathF(reqData[i])
		curr.UpUrl, err = s3serv.Store_presign(fpath, time.Minute)
		if err != nil {
			return
		}

		curr.FilePath = fpath

		payload[reqData[i]] = curr

	}

	return

}

func (ur upload_routes_typ) Upload(w http.ResponseWriter, r *http.Request) {
	var stat_code = 0
	var payload interface{}
	var err error

	defer (func() {
		if err != nil {
			// Contributor limiti dolduysa frontendin ayirt edebilmesi icin
			// standart bir hata kodu ve mesaj dondur.
			if errors.Is(err, dbscripts.ErrGuestLimitReached) {
				_ = networkutils.SendErrorJSON(
					w,
					http.StatusForbidden,
					"CONTRIBUTOR_LIMIT_REACHED",
					"Contributor limit reached for this event.",
				)
				return
			}
			if stat_code == 0 {
				stat_code = 500
			}
			http.Error(w, err.Error(), stat_code)
			return
		}

		networkutils.SendJson(payload, w)
	})()

	claims, ok := r.Context().Value("claims").(auth.TokenClaims)
	if !ok || claims.Role != "auth" {
		err = errors.New("unauthorized")
		return
	}

	// Ne: Govde ya eski bicim ["a.jpg"] ya da yeni bicim [{"name":"a.jpg","size":123}].
	// Neden: Frontend'in ortak uploadFiles yardimcisi 2.17'den beri (046cb5c) her yuklemede
	//        boyutu da gonderiyor; burasi yalnizca duz isim dizisini cozdugu icin 8 Eylul'den
	//        itibaren etkinlik gorseli ve QR logosu yuklemeleri "gu2 | json: cannot unmarshal
	//        object into Go value of type string" ile 500 donuyordu. Boyut burada kullanilmiyor
	//        (host yuklemeleri kotaya girmiyor), yalnizca kabul ediliyor.
	fNames, _, err := decodeUploadRequest(r)
	if err != nil {
		err = utils.Tag_err("gu2", err)
		return
	}

	purpose := mux.Vars(r)["purpose"]
	switch purpose {
	case "qr_logo":
		fallthrough
	case "album_cover":
		fallthrough
	case "event_image":
		if len(fNames) != 1 {
			err = errors.New("only one file is allowed")
			return
		}
		break

	default:
		err = errors.New("invalid upload purpose")
		return
	}

	var pathF func(string) string
	fileUUids := make(map[string]string)

	for _, fileName := range fNames {
		uuid := uuid.New().String()
		packedUUID, err := utils.UUID.PackUUID(uuid)
		if err != nil {
			err = utils.Tag_err("gu21", err)
			return
		}
		fileUUids[fileName] = packedUUID
	}

	userPackedUID, err := utils.UUID.PackUUID(claims.UserUID)
	if err != nil {
		err = utils.Tag_err("gu22", err)
		return
	}

	pathF = func(fileName string) string {
		ext := path.Ext(fileName)
		return fmt.Sprintf("/uload/%s/%s/%s%s", userPackedUID, purpose, fileUUids[fileName], ext)
	}

	payload, err = presignMany(fNames, pathF)

}

func (ur upload_routes_typ) GuestUpload(w http.ResponseWriter, r *http.Request) {
	var stat_code = 0
	var payload interface{}
	var err error

	defer (func() {
		if err != nil {
			// Ne: Limit hatalari duz metin yerine kodlu JSON doner.
			// Neden: Frontend "paket doldu" ile "bir sey ters gitti" arasindaki farki
			//        gosterebilsin; eskiden hepsi ayni genel 403 mesajina dusuyordu.
			if code, msg, ok := uploadLimitError(err); ok {
				_ = networkutils.SendErrorJSON(w, http.StatusForbidden, code, msg)
				return
			}
			if stat_code == 0 {
				stat_code = 500
			}
			http.Error(w, err.Error(), stat_code)
			return
		}

	})()

	fmt.Println("GuestUpload", r.Context().Value("claims"))

	claims, ok := r.Context().Value("claims").(auth.TokenClaims)
	if !ok {
		err = errors.New("unauthorized22")
		return
	}

	eventPackedUID := mux.Vars(r)["eventPackedUid"]
	eventUID, err := utils.UUID.UnpackUUID(eventPackedUID)
	if err != nil {
		err = utils.Tag_err("gu1", err)
		return
	}

	utype := mux.Vars(r)["utype"]
	if !slices.Contains(utypes, utype) {
		err = errors.New("invalid upload type")
		return
	}

	if utype == "voice" {
		has_voice, err := dbscripts.Has_feature(eventUID, dbscripts.FeatureVoice)
		if err != nil {
			stat_code = http.StatusForbidden
			err = utils.Tag_err("gu1.5", err)
			return
		}
		if !has_voice {
			err = errors.New("feature not purchased")
			stat_code = http.StatusForbidden
			return
		}
	}

	// Ne: Istek govdesi ya eski bicim ["a.jpg"] ya da yeni bicim [{"name":"a.jpg","size":123}].
	// Neden: Backend frontend'den once deploy ediliyor; o pencerede eski arayuz hala
	//        duz isim dizisi gonderiyor ve yuklemeler kirilmamali. Boyut bildirilmezse
	//        0 sayilir, yani depolama limitine katkisi olmaz.
	reqData, fileSizes, err := decodeUploadRequest(r)
	if err != nil {
		err = utils.Tag_err("gu2", err)
		return
	}

	var totalBytes int64
	for _, name := range reqData {
		totalBytes += fileSizes[name]
	}

	// Ne: Yuklemenin gidecegi album. ?album=<packedAlbumUid> verilmezse General.
	// Nasil: Album bu etkinlige ait, silinmemis, yuklemeye acik ve (private/protected ise)
	//        token'da acik olmali; aksi halde 403 + kod. Guestbook (voice) albumsuz kalir.
	// Neden: RLS yalnizca okumayi suzer; INSERT membox-serv'den yapildigi icin kural burada.
	albumUID := ""
	if utype != "voice" {
		albumPacked := r.URL.Query().Get("album")
		if albumPacked == "" {
			albumUID, err = dbscripts.Default_album(eventUID)
			if err != nil {
				err = utils.Tag_err("gu2.05", err)
				return
			}
		} else {
			albumUID, err = utils.UUID.UnpackUUID(albumPacked)
			if err != nil {
				err = utils.Tag_err("gu2.06", err)
				stat_code = http.StatusBadRequest
				return
			}
		}
		// General dahil her hedef ayni kuraldan gecer: host General'de yuklemeyi kapattiysa
		// (guest_upload=false) parametresiz yukleme de UPLOADS_CLOSED ile reddedilir.
		var album dbscripts.Album
		album, err = dbscripts.Get_album(albumUID)
		if err == nil {
			err = dbscripts.Guest_album_upload_access(album, eventUID, claims.Al)
		}
		if err != nil {
			if sendAlbumGuestError(w, err) {
				err = nil
				return
			}
			err = utils.Tag_err("gu2.07", err)
			return
		}
	}

	// Etkinlik ve misafir bazli dort limit (medya adedi, depolama, misafir adedi, misafir boyutu).
	err = dbscripts.Check_upload_limits(eventUID, claims.UserUID, len(reqData), totalBytes)
	if err != nil {
		stat_code = http.StatusForbidden
		// Etkinligin limiti doldu: sahibe "limit doldu" maili (bir kez; storage_cron/limit_mail.go).
		if errors.Is(err, dbscripts.ErrStorageLimitReached) {
			storagecron.LimitReached(eventUID, "storage")
		} else if errors.Is(err, dbscripts.ErrMediaLimitReached) {
			storagecron.LimitReached(eventUID, "media")
		}
		if _, _, ok := uploadLimitError(err); !ok {
			err = utils.Tag_err("gu2.1", err)
		}
		return
	}

	// Demo etkinligi: sahip olmayan ziyaretci en fazla DemoGuestMediaLimit dosya tutar (paketin
	// misafir limitinden bagimsiz; demo Premium bir etkinlik ve orada misafir limiti yok).
	err = checkDemoGuestLimit(eventUID, claims.UserUID, len(reqData))
	if err != nil {
		stat_code = http.StatusForbidden
		if _, _, ok := uploadLimitError(err); !ok {
			err = utils.Tag_err("gu2.15", err)
		}
		return
	}

	// Paylasim aninda limiti contributor bazinda kontrol et.
	err = dbscripts.Check_contributor_limit_for_upload(eventUID, claims.UserUID)
	if err != nil {
		stat_code = http.StatusForbidden
		// Tag_err yeni bir hata uretir ve errors.Is zincirini koparir; limit hatasini
		// oldugu gibi birakiyoruz ki defer onu CONTRIBUTOR_LIMIT_REACHED koduna cevirebilsin.
		if _, _, ok := uploadLimitError(err); !ok {
			err = utils.Tag_err("gu2.2", err)
		}
		return
	}

	uuidMap := make(map[string]string)
	packedUUIDMap := make(map[string]string)

	for _, fileName := range reqData {
		uuid := uuid.New().String()
		uuidMap[fileName] = uuid
		packedUUID, err := utils.UUID.PackUUID(uuid)
		if err != nil {
			err = utils.Tag_err("gu21", err)
			return
		}
		packedUUIDMap[fileName] = packedUUID
	}

	pathF := func(fileName string) string {
		return fmt.Sprintf("/events/%s/%s/%s", eventPackedUID, packedUUIDMap[fileName], fileName)
	}

	payload, err = presignMany(reqData, pathF)
	if err != nil {
		err = utils.Tag_err("gu3", err)
		return
	}

	// Ne: Satirlar received_at NULL yazilir ve cevaptan ONCE eklenir.
	// Neden: Dosya tarayicidan dogrudan S3'e gidiyor; PUT yarida kalirsa (25 Eylul, otobusteki
	//        mobil ag) satir kaliyor ve galeri olmayan dosyayi gri kutu olarak gosteriyordu.
	//        NULL satiri PostgREST rolleri gormez; dosya S3'e ulasinca /confirm ya da
	//        upload_receipt taramasi doldurur. Eskiden satir cevaptan sonra ekleniyordu: ekleme
	//        patlarsa misafir satirsiz bir dosya yukluyordu, simdi ise /confirm'un bulacagi satir
	//        misafir PUT'a baslamadan var.
	ib := sqlbuilder.NewInsertBuilder()
	ib.InsertInto("uploads")
	ib.Cols(
		"uid",
		"upload_type",
		"client_uid",
		"event_uid",
		"value",
		"album_uid",
		"size_bytes",
		"received_at",
	)

	for i := 0; i < len(reqData); i++ {
		var albumVal interface{}
		if albumUID != "" {
			albumVal = albumUID
		}
		ib.Values(
			uuidMap[reqData[i]],
			utype,
			claims.UserUID,
			eventUID,
			pathF(reqData[i]),
			albumVal,
			fileSizes[reqData[i]],
			nil,
		)
	}

	err = db.Exec(ib)
	if err != nil {
		err = utils.Tag_err("gu4", err)
		return
	}

	err = networkutils.SendJson(payload, w)
	if err != nil {
		err = utils.Tag_err("gu3.1", err)
		return
	}

}

// uploadConfirmRequest, /confirm govdesinin tek ogesi: presign'in dondurdugu filePath ve
// tarayicinin PUT'u basarili gorup gormedigi.
type uploadConfirmRequest struct {
	Path string `json:"path"`
	OK   bool   `json:"ok"`
}

// En fazla bu kadar yol tek istekte; her biri bir S3 HEAD demek.
const maxConfirmPaths = 50

// GuestUploadConfirm, misafirin PUT'u bittikten sonra dosyanin S3'e gercekten ulasip
// ulasmadigini sorar ve satiri buna gore sonuclandirir (uploadreceipt.Resolve).
//
// POST /api/guest/upload/{eventPackedUid}/confirm
// Govde: [{"path": "/events/...", "ok": true}]
// Cevap: {"/events/...": "received" | "pending" | "missing" | "empty"}
//
// ok=false (PUT hata verdi) ve dosya yoksa satir silinir, misafirin kotasi hemen bosalir.
// ok=true ama dosya yoksa satir silinmez: tarayici basari gordugu halde HEAD bulamadiysa karar
// taramaya birakilir. PUT hata verse de dosya S3'e ulasmissa (cevap yolda kaybolmus) satir
// "received" olur ve misafir yeniden yuklemez.
func (ur upload_routes_typ) GuestUploadConfirm(w http.ResponseWriter, r *http.Request) {
	var stat_code = 0
	var payload interface{}
	var err error

	defer (func() {
		if err != nil {
			if stat_code == 0 {
				stat_code = 500
			}
			http.Error(w, err.Error(), stat_code)
			return
		}

		networkutils.SendJson(payload, w)
	})()

	claims, ok := r.Context().Value("claims").(auth.TokenClaims)
	if !ok {
		err = errors.New("unauthorized")
		stat_code = http.StatusUnauthorized
		return
	}

	eventUID, err := utils.UUID.UnpackUUID(mux.Vars(r)["eventPackedUid"])
	if err != nil {
		err = utils.Tag_err("guc1", err)
		stat_code = http.StatusBadRequest
		return
	}

	var reqData []uploadConfirmRequest
	if err = json.NewDecoder(r.Body).Decode(&reqData); err != nil {
		err = utils.Tag_err("guc2", err)
		stat_code = http.StatusBadRequest
		return
	}
	if len(reqData) == 0 || len(reqData) > maxConfirmPaths {
		err = fmt.Errorf("expected 1-%d paths", maxConfirmPaths)
		stat_code = http.StatusBadRequest
		return
	}

	// "duplicate"i yalnizca onu tanidigini ?dedupe=1 ile soyleyen arayuze don. Eski arayuz (deploy'dan
	// once acilmis sayfalar) onu basarisiz sayip dosyayi tekrar yukluyor ve sonunda hata gosteriyordu;
	// dosya zaten albumde oldugu icin ona "received" demek dogru.
	knowsDuplicate := r.URL.Query().Get("dedupe") == "1"

	result := make(map[string]uploadreceipt.Status, len(reqData))
	for _, item := range reqData {
		upload, found, lookupErr := dbscripts.Guest_upload_by_path(eventUID, claims.UserUID, item.Path)
		if lookupErr != nil {
			err = lookupErr
			return
		}
		if !found {
			// Bu misafire ait degil ya da onceki bir /confirm onu zaten sildi.
			result[item.Path] = uploadreceipt.Missing
			continue
		}

		status, resolveErr := uploadreceipt.Resolve(upload, !item.OK)
		if resolveErr != nil {
			// S3'e ya da DB'ye ulasilamadi; satir bekliyor, tarama tekrar bakacak.
			fmt.Printf("[upload.confirm] %s: %v\n", item.Path, resolveErr)
		}
		if status == uploadreceipt.Duplicate && !knowsDuplicate {
			status = uploadreceipt.Received
		}
		result[item.Path] = status
	}

	payload = result
}

// Delete permanently deletes an upload from the database and S3.
// Requires the user to be an admin of the event associated with the upload.
func (ur upload_routes_typ) Delete(w http.ResponseWriter, r *http.Request) {
	var stat_code = 0
	var payload interface{}
	var err error

	defer (func() {
		if err != nil {
			if errors.Is(err, dbscripts.ErrEventClosed) {
				_ = networkutils.SendErrorJSON(
					w,
					http.StatusGone,
					"EVENT_CLOSED",
					networkutils.EventClosedMessage(r),
				)
				return
			}
			if stat_code == 0 {
				stat_code = 500
			}
			http.Error(w, err.Error(), stat_code)
			return
		}

		networkutils.SendJson(payload, w)
	})()

	claims, ok := r.Context().Value("claims").(auth.TokenClaims)
	if !ok || claims.Role != "auth" {
		err = errors.New("unauthorized")
		stat_code = http.StatusUnauthorized
		return
	}

	uploadPackedUID := mux.Vars(r)["uploadPackedUid"]
	uploadUID, err := utils.UUID.UnpackUUID(uploadPackedUID)
	if err != nil {
		err = utils.Tag_err("ud1", err)
		return
	}

	// Query the upload to get its event_uid and S3 path
	uploadBldr := sqlbuilder.BuildNamed(`
		SELECT event_uid, value
		FROM uploads
		WHERE uid = ${upload_uid}
	`, map[string]interface{}{
		"upload_uid": uploadUID,
	})

	uploadRes, queryErr := db.Query_one(uploadBldr)
	if queryErr != nil {
		err = utils.Tag_err("ud2", queryErr)
		return
	}

	if len(uploadRes) == 0 {
		payload = map[string]interface{}{
			"success":         true,
			"already_deleted": true,
		}
		stat_code = http.StatusOK
		return
	}

	if string(uploadRes[0]) == "" {
		err = errors.New("upload not found")
		stat_code = http.StatusNotFound
		return
	}

	eventUID := string(uploadRes[0])
	s3Path := string(uploadRes[1])

	// Verify user is admin of this event
	isAdmin, err := dbscripts.Is_events_admin(eventUID, claims.UserUID)
	if errors.Is(err, dbscripts.ErrEventClosed) {
		return
	}
	if err != nil {
		err = utils.Tag_err("ud3", err)
		return
	}
	if !isAdmin {
		err = errors.New("forbidden")
		stat_code = http.StatusForbidden
		return
	}

	// Delete the upload from the database
	deleteBldr := sqlbuilder.BuildNamed(`
		DELETE FROM uploads
		WHERE uid = ${upload_uid}
	`, map[string]interface{}{
		"upload_uid": uploadUID,
	})

	if err = db.Exec(deleteBldr); err != nil {
		err = utils.Tag_err("ud4", err)
		return
	}

	// Delete from S3 (fire and forget - log error but don't fail the operation)
	if s3Path != "" {
		if s3Err := s3wrap.Public_s3.Rm(s3Path); s3Err != nil {
			// Log the error but don't fail the operation
			fmt.Printf("[upload.delete] S3 deletion failed for %s: %v\n", s3Path, s3Err)
		}
	}

	payload = map[string]interface{}{
		"success": true,
	}
	stat_code = http.StatusOK
}

type deleteTrashedReq struct {
	All        bool     `json:"all"`
	UploadUIDs []string `json:"upload_uids"`
}

// DeleteTrashed, etkinligin copteki foto/videolarini kalici siler: {"all": true} tum copu,
// {"upload_uids": [...]} yalnizca secilenleri (musteri 2 Kasim, 2.26: "delete all, multi delete").
// Yalnizca etkinlik yoneticisi; copte olmayan ya da baska etkinlige ait uid'ler atlanir.
func (ur upload_routes_typ) DeleteTrashed(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, code, message string) {
		_ = networkutils.SendErrorJSON(w, status, code, message)
	}

	claims, ok := r.Context().Value("claims").(auth.TokenClaims)
	if !ok || claims.Role != "auth" {
		fail(http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}

	eventUID, err := utils.UUID.UnpackUUID(mux.Vars(r)["eventPackedUid"])
	if err != nil {
		fail(http.StatusBadRequest, "BAD_REQUEST", "invalid event id")
		return
	}

	var req deleteTrashedReq
	if err = json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(http.StatusBadRequest, "BAD_REQUEST", "bad request")
		return
	}
	if !req.All && len(req.UploadUIDs) == 0 {
		fail(http.StatusBadRequest, "BAD_REQUEST", "nothing to delete")
		return
	}
	if !req.All {
		for _, uid := range req.UploadUIDs {
			if _, parseErr := uuid.Parse(uid); parseErr != nil {
				fail(http.StatusBadRequest, "BAD_REQUEST", "invalid upload id")
				return
			}
		}
	}

	isAdmin, err := dbscripts.Is_events_admin(eventUID, claims.UserUID)
	if errors.Is(err, dbscripts.ErrEventClosed) {
		fail(http.StatusGone, "EVENT_CLOSED", networkutils.EventClosedMessage(r))
		return
	}
	// Is_events_admin yonetici olmayana hata ("unauthorized") doner; orders.go gibi hepsi 403.
	if err != nil || !isAdmin {
		fail(http.StatusForbidden, "FORBIDDEN", "forbidden")
		return
	}

	uids := req.UploadUIDs
	if req.All {
		uids = nil
	}
	deleted, err := eventcleanup.DeleteTrashedMedia(eventUID, uids)
	if err != nil {
		fmt.Printf("[upload.delete_trashed] %s: %v\n", eventUID, err)
		fail(http.StatusInternalServerError, "INTERNAL", "internal error")
		return
	}

	networkutils.SendJson(map[string]interface{}{"success": true, "deleted": deleted}, w)
}

// uploadFileRequest, yeni istek biciminin tek ogesi: dosya adi ve istemcinin bildirdigi boyut.
type uploadFileRequest struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// decodeUploadRequest, misafir presign govdesini iki bicimde de okur:
// eski ["a.jpg"] ve yeni [{"name":"a.jpg","size":123}].
// Donen map dosya adindan boyuta; bildirilmeyen boyut 0'dir.
func decodeUploadRequest(r *http.Request) (names []string, sizes map[string]int64, err error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, nil, err
	}

	sizes = map[string]int64{}

	var withSizes []uploadFileRequest
	if json.Unmarshal(raw, &withSizes) == nil && len(withSizes) > 0 && withSizes[0].Name != "" {
		for _, f := range withSizes {
			if f.Name == "" {
				return nil, nil, errors.New("file name is required")
			}
			if f.Size < 0 {
				return nil, nil, errors.New("file size cannot be negative")
			}
			names = append(names, f.Name)
			sizes[f.Name] = f.Size
		}
		return names, sizes, nil
	}

	if err = json.Unmarshal(raw, &names); err != nil {
		return nil, nil, err
	}
	for _, n := range names {
		sizes[n] = 0
	}
	return names, sizes, nil
}

// uploadLimitError, limit hatalarini frontend'in tanidigi koda ve mesaja cevirir.
// checkDemoGuestLimit, etkinlik demo ise ve yukleyen sahip/ortak yonetici degilse demo limitini uygular.
// Demo olmayan etkinlikte tek bir site_settings okumasi yapar ve nil doner.
func checkDemoGuestLimit(eventUID string, participantUID string, newCount int) error {
	demo, err := dbscripts.Is_demo_event(eventUID)
	if err != nil || !demo {
		return err
	}
	owners, err := auth.EventAdminParticipantUIDs(eventUID)
	if err != nil {
		return err
	}
	if slices.Contains(owners, participantUID) {
		return nil
	}
	return dbscripts.Check_demo_guest_limit(eventUID, participantUID, newCount)
}

func uploadLimitError(err error) (code string, message string, ok bool) {
	switch {
	case errors.Is(err, dbscripts.ErrGuestLimitReached):
		return "CONTRIBUTOR_LIMIT_REACHED", "Contributor limit reached for this event.", true
	case errors.Is(err, dbscripts.ErrMediaLimitReached):
		return "MEDIA_LIMIT_REACHED", "This event has reached its media limit.", true
	case errors.Is(err, dbscripts.ErrStorageLimitReached):
		return "STORAGE_LIMIT_REACHED", "This event has reached its storage limit.", true
	case errors.Is(err, dbscripts.ErrGuestMediaLimitReached):
		return "GUEST_MEDIA_LIMIT_REACHED", "You have reached the number of files you can upload to this event.", true
	case errors.Is(err, dbscripts.ErrGuestStorageLimitReached):
		return "GUEST_STORAGE_LIMIT_REACHED", "You have reached the total upload size allowed for this event.", true
	}
	return "", "", false
}
