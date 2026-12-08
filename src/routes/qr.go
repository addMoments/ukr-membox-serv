package routes

import (
	"encoding/json"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"membox-serv/src/auth"
	dbscripts "membox-serv/src/db_scripts"
	networkutils "membox-serv/src/network_utils"
	"membox-serv/src/qr"
	s3wrap "membox-serv/src/s3-wrap"
	"membox-serv/src/utils"
	"net/http"
	"strings"

	db "membox-serv/src/db_layer"

	"github.com/gorilla/mux"
	"github.com/yeqown/go-qrcode/writer/standard"
	"golang.org/x/image/draw"
)

type adjust_qr_req struct {
	BgColor string `json:"bgColor"`
	FgColor string `json:"fgColor"`
	Shape   string `json:"shape"`
	Logo    string `json:"logo"`
	// NoLogo: "Don't use a logo" isaretli. Logo yolu yine kaydedilir ki isaret kalkinca geri gelsin.
	NoLogo bool `json:"noLogo"`
}

// QR ayarlari events.qr_settings'te hedef basina tutulur (34-qr-settings.sql):
// ana QR "event" anahtarinda, album QR'lari albumun uid'i altinda.
const qrSettingsEventKey = "event"

// validQRLogoPath: logo yalnizca QR logosu yuklemesinden gelebilir (/uload/<user>/qr_logo/<id>.<ext>).
func validQRLogoPath(p string) bool {
	return strings.HasPrefix(p, "/uload/") && strings.Contains(p, "/qr_logo/") && !strings.Contains(p, "..")
}

// saveQRSettings, uretilen QR'in ayarini etkinlik kaydina yazar.
// Neden: Eskiden ayar yalnizca tarayicida (logo hic) tutuluyordu ve QR sayfasi her acilista QR'i
// yeniden uretiyordu; sayfaya donen host basili QR'daki logoyu siliyordu (Fatih, 8 Aralik 2026 videosu).
func saveQRSettings(eventUID string, key string, req adjust_qr_req) error {
	val, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = db.Db().Exec(`UPDATE events
		   SET qr_settings = jsonb_set(COALESCE(qr_settings, '{}'::jsonb), ARRAY[$2::text], $3::jsonb, true)
		 WHERE uid = $1`, eventUID, key, string(val))
	return err
}

// Get_qr_settings: GET /api/qr/{eventPackedUid}/settings — etkinligin tum QR ayarlari
// ({"event": {...}, "<albumUid>": {...}}), yalniz etkinlik yoneticisine.
func Get_qr_settings(w http.ResponseWriter, r *http.Request) {
	claims, ok := r.Context().Value("claims").(auth.TokenClaims)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	eventUID, err := utils.UUID.UnpackUUID(mux.Vars(r)["eventPackedUid"])
	if err != nil {
		http.Error(w, "invalid event", http.StatusBadRequest)
		return
	}
	isAdmin, err := dbscripts.Is_events_admin(eventUID, claims.UserUID)
	if errors.Is(err, dbscripts.ErrEventClosed) {
		_ = networkutils.SendErrorJSON(w, http.StatusGone, "EVENT_CLOSED", networkutils.EventClosedMessage(r))
		return
	}
	// Is_events_admin yonetici olmayana "unauthorized" hatasi doner.
	if err != nil && err.Error() == "unauthorized" {
		http.Error(w, "unauthorized", http.StatusForbidden)
		return
	}
	if err != nil {
		http.Error(w, utils.Tag_err("qrs1", err).Error(), http.StatusInternalServerError)
		return
	}
	if !isAdmin {
		http.Error(w, "unauthorized", http.StatusForbidden)
		return
	}
	var raw []byte
	if err = db.Db().QueryRow(`SELECT COALESCE(qr_settings, '{}'::jsonb) FROM events WHERE uid = $1`, eventUID).Scan(&raw); err != nil {
		http.Error(w, utils.Tag_err("qrs2", err).Error(), http.StatusInternalServerError)
		return
	}
	_ = networkutils.SendJson(json.RawMessage(raw), w)
}

func Adjust_event_qr(w http.ResponseWriter, r *http.Request) {
	var stat_code = 0
	var payload = []byte{}
	var err error

	defer (func() {
		if err != nil {
			if errors.Is(err, dbscripts.ErrEventClosed) {
				_ = networkutils.SendErrorJSON(w, http.StatusGone, "EVENT_CLOSED", networkutils.EventClosedMessage(r))
				return
			}
			if stat_code == 0 {
				stat_code = 500
			}
			http.Error(w, err.Error(), stat_code)
			return
		}
		if stat_code == 0 {
			stat_code = 200
		}
		w.WriteHeader(stat_code)
		w.Write(payload)
	})()

	claims, ok := r.Context().Value("claims").(auth.TokenClaims)
	if !ok {
		err = errors.New("unauthorized")
		return
	}

	eventPackedUID := mux.Vars(r)["eventPackedUid"]
	eventUID, err := utils.UUID.UnpackUUID(eventPackedUID)
	if err != nil {
		err = utils.Tag_err("mce1", err)
		return
	}

	is_admin, err := dbscripts.Is_events_admin(eventUID, claims.UserUID)
	if errors.Is(err, dbscripts.ErrEventClosed) {
		return
	}
	if err != nil {
		err = utils.Tag_err("gu2", err)
		return
	}
	if !is_admin {
		err = errors.New("unauthorized")
		return
	}

	var req adjust_qr_req
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		err = utils.Tag_err("mce2", err)
		return
	}

	opts, err := buildQROptions(req)
	if err != nil {
		return
	}

	err = qr.UpdateEventQR(eventPackedUID, opts...)
	if err != nil {
		err = utils.Tag_err("mce5", err)
		return
	}

	if err = saveQRSettings(eventUID, qrSettingsEventKey, req); err != nil {
		err = utils.Tag_err("mce6", err)
		return
	}

	payload = []byte("ok")
	return

}

// defaultQRReq: album olusturuldugunda / QR'i eksik albumde host hic ayar yapmadan
// paylasabilsin diye kullanilan varsayilan gorunum (frontend DEFAULT_SETTINGS ile ayni).
var defaultQRReq = adjust_qr_req{BgColor: "#FFFFFF", FgColor: "#2D2926", Shape: "circle"}

// buildQROptions, renk/sekil/logo istegini go-qrcode secenekelerine cevirir.
// Etkinlik ve album QR uclari ayni govdeyi kullanir.
func buildQROptions(req adjust_qr_req) (opts []standard.ImageOption, err error) {
	if req.FgColor == "" {
		req.FgColor = defaultQRReq.FgColor
	}
	if req.BgColor == "" {
		req.BgColor = defaultQRReq.BgColor
	}
	if req.Shape == "" {
		req.Shape = defaultQRReq.Shape
	}

	opts = []standard.ImageOption{
		standard.WithFgColorRGBHex(req.FgColor),
		standard.WithBgColorRGBHex(req.BgColor),
	}

	if req.Shape != "rectangle" {
		shape, ok := qr.QrShapes[req.Shape]
		if !ok {
			err = errors.New("invalid shape")
			return
		}
		opts = append(opts, shape)
	}

	if req.Logo != "" && !validQRLogoPath(req.Logo) {
		err = errors.New("invalid logo")
		return
	}

	if req.Logo != "" && !req.NoLogo {
		var logo io.ReadCloser
		logo, err = s3wrap.Public_s3.Get(req.Logo)
		if err != nil {
			err = utils.Tag_err("mce4", err)
			return
		}
		defer logo.Close()

		var img image.Image
		img, _, err = image.Decode(logo)
		if err != nil {
			err = utils.Tag_err("mce4.1", err)
			return
		}

		// Scale logo to reasonable size for QR code (max 164x164)
		bounds := img.Bounds()
		maxSize := 164
		w, h := bounds.Dx(), bounds.Dy()
		if w > maxSize || h > maxSize {
			scale := float64(maxSize) / float64(max(w, h))
			newW := int(float64(w) * scale)
			newH := int(float64(h) * scale)
			scaled := image.NewRGBA(image.Rect(0, 0, newW, newH))
			draw.CatmullRom.Scale(scaled, scaled.Bounds(), img, bounds, draw.Over, nil)
			img = scaled
		}

		opts = append(opts, standard.WithLogoImage(img))
		opts = append(opts, standard.WithLogoSafeZone())
	}

	return
}
