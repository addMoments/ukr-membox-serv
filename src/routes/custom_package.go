package routes

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"membox-serv/src/auth"
	db "membox-serv/src/db_layer"
	dbscripts "membox-serv/src/db_scripts"
	"membox-serv/src/mycrypto"
	networkutils "membox-serv/src/network_utils"
	"membox-serv/src/types"
	"membox-serv/src/utils"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/huandu/go-sqlbuilder"
)

// Musteriye ozel paket (Fatih 7 Aralik 2026; 33-custom-packages.sql).
//
// Admin mevcut bir paketten kopya bir urun olusturur (options.custom_package = true, is_enabled = false;
// Services & Prices'ta ve satin almada gorunmez) ve onu Admin > Products'taki paket formuyla duzenler.
// Paketin tek kullanimlik linki /special-packages/claim/<token>: linki ilk acan kisi hesabiyla paketi alir.
// Alinca odenmis sayilan bir siparis (provider "custom", tutar paketin fiyati; odeme sitenin disinda,
// LiqPay linkiyle) ve etkinlik acilir. Etkinligin limitleri her paket gibi urun satirindan okunur, yani
// admin paketi sonradan duzenlerse alinmis etkinlik de yeni limitleri kullanir.

type custom_package_routes_typ struct{}

var CustomPackageRoutes custom_package_routes_typ

// customPackageSiteRoot, linkin adresi. Canli sitede WordPress .htaccess /special-packages/* yolunu SPA'ya
// verir (yeni kural gerekmez).
const customPackageClaimPath = "/special-packages/claim/"

func customPackageLink(token string) string {
	return "https://addmoments.com.ua" + customPackageClaimPath + token
}

func newCustomPackageToken() (string, error) {
	buf := make([]byte, 18)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// Kopyada tasinmayan secenekler: ozel paket sayfasi (special_*), yukseltme tanimi ve kart gorselleri.
var customPackageDroppedOptions = []string{
	"special_package", "special_section", "special_image", "special_mobile_image",
	"upgrade_kind", "upgrade_from", "upgrade_for", "upgrade_to", "image", "mobile_image",
	"more_bullets_en", "more_bullets_uk",
}

type customPackageCreateReq struct {
	BaseProductUID string `json:"base_product_uid"`
	Name           string `json:"name"`
	ClientNote     string `json:"client_note"`
}

// AdminCreate, POST /api/admin/custom-packages. Secilen paketin kopyasini olusturur ve ilk linkini uretir.
func (cp custom_package_routes_typ) AdminCreate(w http.ResponseWriter, r *http.Request) {
	claims, _ := r.Context().Value("claims").(auth.TokenClaims)

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		http.Error(w, utils.Tag_err("cpc1", err).Error(), http.StatusBadRequest)
		return
	}
	var in customPackageCreateReq
	if json.Unmarshal(body, &in) != nil {
		_ = networkutils.SendErrorJSON(w, http.StatusBadRequest, "INVALID_INPUT", "invalid request")
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	in.ClientNote = strings.TrimSpace(in.ClientNote)
	if in.Name == "" || in.BaseProductUID == "" {
		_ = networkutils.SendErrorJSON(w, http.StatusBadRequest, "INVALID_INPUT", "package name and base package are required")
		return
	}
	if len(in.Name) > 200 || len(in.ClientNote) > 2000 {
		_ = networkutils.SendErrorJSON(w, http.StatusBadRequest, "INVALID_INPUT", "name or note is too long")
		return
	}

	sb := sqlbuilder.NewSelectBuilder()
	sb.Select("options", "is_add_on").From("products").Where(sb.Equal("uid", in.BaseProductUID))
	row, err := db.Query_one(sb)
	if err != nil || string(row[1]) == "true" {
		_ = networkutils.SendErrorJSON(w, http.StatusNotFound, "BASE_NOT_FOUND", "base package not found")
		return
	}
	options := types.Js_object{}
	if len(row[0]) > 0 {
		if err = json.Unmarshal(row[0], &options); err != nil {
			http.Error(w, utils.Tag_err("cpc2", err).Error(), http.StatusInternalServerError)
			return
		}
	}
	if options["upgrade_kind"] != nil || options["custom_package"] == true {
		_ = networkutils.SendErrorJSON(w, http.StatusBadRequest, "INVALID_BASE", "choose a core or special package as the base")
		return
	}
	for _, key := range customPackageDroppedOptions {
		delete(options, key)
	}
	options["custom_package"] = true

	suffix, err := newCustomPackageToken()
	if err != nil {
		http.Error(w, utils.Tag_err("cpc3", err).Error(), http.StatusInternalServerError)
		return
	}
	productID := "custom_" + strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(suffix))[:10]

	// Fiyat, limitler, sureler ve ozellikler kopyalanir; ad admin'in verdigi ad olur (iki dilde ayni, formdan
	// degistirilebilir). Aciklama ve kart maddeleri bos baslar: temel paketin metni ("FOR THE WHOLE SCHOOL",
	// "20 GB ...") musterinin link sayfasinda yanlis olurdu; sayfa limitleri sayilardan yazar.
	// Kapali ve priority 1: hicbir listede gorunmez, satin alinamaz.
	const insert = `INSERT INTO products (id, price, display_name_en, display_name_uk, options, priority,
		fullfillment_type, is_add_on, is_enabled, granted_features)
	SELECT $1, price, $2, $2, $3::jsonb, 1, fullfillment_type, FALSE, FALSE, granted_features
	  FROM products WHERE uid = $4
	RETURNING uid`
	var productUID string
	if err = db.Db().QueryRow(insert, productID, in.Name, options.Json(), in.BaseProductUID).Scan(&productUID); err != nil {
		http.Error(w, utils.Tag_err("cpc4", err).Error(), http.StatusInternalServerError)
		return
	}

	link, err := insertCustomPackageLink(productUID, in.ClientNote, claims.UserUID)
	if err != nil {
		http.Error(w, utils.Tag_err("cpc5", err).Error(), http.StatusInternalServerError)
		return
	}
	fmt.Printf("[custom_package] created product=%s id=%s base=%s by=%s\n", productUID, productID, in.BaseProductUID, claims.UserUID)

	// 200 (201 degil): on yuzdeki fetch 201 govdesini "goto:" icin okur, JSON kaybolurdu.
	networkutils.SendJson(types.Js_object{"product_uid": productUID, "product_id": productID, "link": link}, w)
}

func insertCustomPackageLink(productUID, clientNote, createdBy string) (types.Js_object, error) {
	token, err := newCustomPackageToken()
	if err != nil {
		return nil, err
	}
	var createdByArg interface{}
	if createdBy != "" {
		createdByArg = createdBy
	}
	var uid string
	var createdAt time.Time
	err = db.Db().QueryRow(`INSERT INTO custom_package_links (product_uid, token, client_note, created_by)
		VALUES ($1, $2, $3, $4) RETURNING uid, created_at`, productUID, token, clientNote, createdByArg).Scan(&uid, &createdAt)
	if err != nil {
		return nil, err
	}
	return types.Js_object{
		"uid": uid, "url": customPackageLink(token), "client_note": clientNote, "state": "open",
		"created_at": createdAt.UTC().Format(time.RFC3339),
	}, nil
}

// AdminList, GET /api/admin/custom-packages: her ozel paketin linkleri, en yenisi once.
func (cp custom_package_routes_typ) AdminList(w http.ResponseWriter, r *http.Request) {
	rows, err := db.Db().Query(`SELECT l.uid, l.product_uid, l.token, l.client_note, l.created_at, l.revoked_at,
			l.claimed_at, COALESCE(u.mail, ''), COALESCE(u.name, ''), COALESCE(l.event_uid::text, ''),
			COALESCE(l.purchase_uid::text, '')
		  FROM custom_package_links l
		  LEFT JOIN users u ON u.uid = l.claimed_by
		 ORDER BY l.created_at DESC`)
	if err != nil {
		http.Error(w, utils.Tag_err("cpl1", err).Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	byProduct := map[string][]types.Js_object{}
	for rows.Next() {
		var uid, productUID, token, note, claimedMail, claimedName, eventUID, purchaseUID string
		var createdAt time.Time
		var revokedAt, claimedAt *time.Time
		if err = rows.Scan(&uid, &productUID, &token, &note, &createdAt, &revokedAt, &claimedAt, &claimedMail, &claimedName, &eventUID, &purchaseUID); err != nil {
			http.Error(w, utils.Tag_err("cpl2", err).Error(), http.StatusInternalServerError)
			return
		}
		link := types.Js_object{
			"uid": uid, "url": customPackageLink(token), "client_note": note,
			"created_at": createdAt.UTC().Format(time.RFC3339), "state": "open",
		}
		switch {
		case claimedAt != nil:
			link["state"] = "claimed"
			link["claimed_at"] = claimedAt.UTC().Format(time.RFC3339)
			link["claimed_by_email"] = claimedMail
			link["claimed_by_name"] = claimedName
			link["purchase_uid"] = purchaseUID
			if eventUID != "" {
				if packed, packErr := utils.UUID.PackUUID(eventUID); packErr == nil {
					link["event_packed_uid"] = packed
				}
			}
		case revokedAt != nil:
			link["state"] = "revoked"
			link["revoked_at"] = revokedAt.UTC().Format(time.RFC3339)
		}
		byProduct[productUID] = append(byProduct[productUID], link)
	}
	if err = rows.Err(); err != nil {
		http.Error(w, utils.Tag_err("cpl3", err).Error(), http.StatusInternalServerError)
		return
	}
	networkutils.SendJson(byProduct, w)
}

// AdminNewLink, POST /api/admin/custom-packages/{productUid}/links: pakete yeni link. Acik bir link varsa 409
// (once iptal edilmeli; ayni paketten ikinci musteri icin yeni link alinmis linkten sonra uretilebilir).
func (cp custom_package_routes_typ) AdminNewLink(w http.ResponseWriter, r *http.Request) {
	claims, _ := r.Context().Value("claims").(auth.TokenClaims)
	productUID := mux.Vars(r)["productUid"]

	var isCustom bool
	if err := db.Db().QueryRow(`SELECT COALESCE((options->>'custom_package')::boolean, FALSE) FROM products WHERE uid = $1`, productUID).Scan(&isCustom); err != nil || !isCustom {
		_ = networkutils.SendErrorJSON(w, http.StatusNotFound, "NOT_FOUND", "custom package not found")
		return
	}

	var note string
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if len(body) > 0 {
		var in struct {
			ClientNote string `json:"client_note"`
		}
		if json.Unmarshal(body, &in) == nil {
			note = strings.TrimSpace(in.ClientNote)
		}
	}
	if len(note) > 2000 {
		_ = networkutils.SendErrorJSON(w, http.StatusBadRequest, "INVALID_INPUT", "note is too long")
		return
	}

	link, err := insertCustomPackageLink(productUID, note, claims.UserUID)
	if err != nil {
		if strings.Contains(err.Error(), "custom_package_links_one_open_idx") {
			_ = networkutils.SendErrorJSON(w, http.StatusConflict, "OPEN_LINK_EXISTS", "this package already has an open link; cancel it first")
			return
		}
		http.Error(w, utils.Tag_err("cpn1", err).Error(), http.StatusInternalServerError)
		return
	}
	networkutils.SendJson(link, w)
}

// AdminRevokeLink, POST /api/admin/custom-packages/links/{linkUid}/revoke: alinmamis linki iptal eder.
func (cp custom_package_routes_typ) AdminRevokeLink(w http.ResponseWriter, r *http.Request) {
	linkUID := mux.Vars(r)["linkUid"]
	res, err := db.Db().Exec(`UPDATE custom_package_links SET revoked_at = NOW()
		WHERE uid = $1 AND claimed_at IS NULL AND revoked_at IS NULL`, linkUID)
	if err != nil {
		http.Error(w, utils.Tag_err("cpr1", err).Error(), http.StatusInternalServerError)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_ = networkutils.SendErrorJSON(w, http.StatusConflict, "NOT_OPEN", "the link is already used or cancelled")
		return
	}
	networkutils.SendJson("ok", w)
}

type customPackageLinkRow struct {
	uid, productUID, claimedBy, eventUID string
	revoked, claimed                     bool
}

func loadCustomPackageLink(token string) (row customPackageLinkRow, err error) {
	var claimedBy, eventUID *string
	var revokedAt, claimedAt *time.Time
	err = db.Db().QueryRow(`SELECT uid, product_uid, claimed_by::text, event_uid::text, revoked_at, claimed_at
		FROM custom_package_links WHERE token = $1`, token).Scan(&row.uid, &row.productUID, &claimedBy, &eventUID, &revokedAt, &claimedAt)
	if err != nil {
		return
	}
	if claimedBy != nil {
		row.claimedBy = *claimedBy
	}
	if eventUID != nil {
		row.eventUID = *eventUID
	}
	row.revoked = revokedAt != nil
	row.claimed = claimedAt != nil
	return
}

func customPackageNumber(options types.Js_object, key string) interface{} {
	if v, ok := options[key]; ok {
		return v
	}
	return nil
}

// PublicGet, GET /api/custom-package/{token}: talep sayfasi icin paketin ozeti ve linkin durumu
// (open / claimed / revoked). Fiyat gosterilmez; anlasma musteriyle disarida yapiliyor.
func (cp custom_package_routes_typ) PublicGet(w http.ResponseWriter, r *http.Request) {
	token := mux.Vars(r)["token"]
	link, err := loadCustomPackageLink(token)
	if err != nil {
		_ = networkutils.SendErrorJSON(w, http.StatusNotFound, "NOT_FOUND", "this link is not valid")
		return
	}

	var nameEN, nameUK, descEN, descUK, bulletsEN, bulletsUK string
	var optionsRaw []byte
	err = db.Db().QueryRow(`SELECT display_name_en, display_name_uk, display_description_en, display_description_uk,
			display_bullets_en, display_bullets_uk, options FROM products WHERE uid = $1`, link.productUID).
		Scan(&nameEN, &nameUK, &descEN, &descUK, &bulletsEN, &bulletsUK, &optionsRaw)
	if err != nil {
		http.Error(w, utils.Tag_err("cpg1", err).Error(), http.StatusInternalServerError)
		return
	}
	options := types.Js_object{}
	_ = json.Unmarshal(optionsRaw, &options)

	state := "open"
	if link.claimed {
		state = "claimed"
	} else if link.revoked {
		state = "revoked"
	}
	payload := types.Js_object{
		"state":                  state,
		"display_name_en":        nameEN,
		"display_name_uk":        nameUK,
		"display_description_en": descEN,
		"display_description_uk": descUK,
		"display_bullets_en":     bulletsEN,
		"display_bullets_uk":     bulletsUK,
		"limits": types.Js_object{
			"storage_gb":              customPackageNumber(options, "storage_gb"),
			"guest_count":             customPackageNumber(options, "guest_count"),
			"media_count":             customPackageNumber(options, "media_count"),
			"guest_media_count":       customPackageNumber(options, "guest_media_count"),
			"guest_storage_gb":        customPackageNumber(options, "guest_storage_gb"),
			"album_count":             customPackageNumber(options, "album_count"),
			"collaborator_count":      customPackageNumber(options, "collaborator_count"),
			"activation_days":         customPackageNumber(options, "activation_days"),
			"storage_days":            customPackageNumber(options, "storage_days"),
			"storage_from_activation": options["storage_from_activation"] == true,
		},
	}
	networkutils.SendJson(payload, w)
}

var errCustomPackageNotFound = errors.New("custom package link not found")
var errCustomPackageRevoked = errors.New("custom package link cancelled")
var errCustomPackageTaken = errors.New("custom package link already used")

// claimCustomPackage, linki userUID icin alir ve etkinligi acar; etkinligin uid'ini doner. Ayni kisi tekrar
// cagirirsa (cift tiklama, sayfayi yenileme) ayni etkinligi doner. Alma tek UPDATE ile yapilir: ayni anda
// iki kisi acsa da yalniz biri alir. Sonraki adimlardan biri hata verirse alma geri birakilir.
func claimCustomPackage(token, userUID string) (eventUID string, err error) {
	var linkUID, productUID string
	err = db.Db().QueryRow(`UPDATE custom_package_links SET claimed_by = $2, claimed_at = NOW()
		WHERE token = $1 AND claimed_at IS NULL AND revoked_at IS NULL
		RETURNING uid, product_uid`, token, userUID).Scan(&linkUID, &productUID)
	if err != nil {
		link, loadErr := loadCustomPackageLink(token)
		switch {
		case loadErr != nil:
			return "", errCustomPackageNotFound
		case link.claimed && link.claimedBy == userUID && link.eventUID != "":
			return link.eventUID, nil
		case link.claimed:
			return "", errCustomPackageTaken
		case link.revoked:
			return "", errCustomPackageRevoked
		}
		return "", utils.Tag_err("cpk1", err)
	}

	release := func() {
		if _, relErr := db.Db().Exec(`UPDATE custom_package_links SET claimed_by = NULL, claimed_at = NULL
			WHERE uid = $1 AND event_uid IS NULL`, linkUID); relErr != nil {
			fmt.Printf("[custom_package] WARN could not release link=%s err=%v\n", linkUID, relErr)
		}
	}

	var productID, priceText, mail, name string
	if err = db.Db().QueryRow(`SELECT id, price::text FROM products WHERE uid = $1`, productUID).Scan(&productID, &priceText); err != nil {
		release()
		return "", utils.Tag_err("cpk2", err)
	}
	if err = db.Db().QueryRow(`SELECT COALESCE(mail, ''), COALESCE(name, '') FROM users WHERE uid = $1`, userUID).Scan(&mail, &name); err != nil {
		release()
		return "", utils.Tag_err("cpk3", err)
	}
	price, err := strconv.ParseFloat(priceText, 64)
	if err != nil {
		release()
		return "", utils.Tag_err("cpk4", err)
	}

	cart := types.Cart{}
	cartUID, cartItems, err := cart.InsertQuantityMapWithConfigs(map[string]int{productID: 1}, nil)
	if err != nil {
		release()
		return "", utils.Tag_err("cpk5", err)
	}
	if err = snapshotCartItemPrices(cartUID, cartItems, [][][]byte{{[]byte(productUID), []byte(priceText), []byte(productID)}}); err != nil {
		release()
		return "", utils.Tag_err("cpk6", err)
	}

	purchaseInfo := types.Js_object{"email": mail, "name": name, "source": "custom_package", "custom_link_uid": linkUID}
	var purchaseUID string
	err = db.Db().QueryRow(`INSERT INTO purchases (purchase_info, cart_uid, provider, gross_total, discount_amount, net_total)
		VALUES ($1::jsonb, $2, 'custom', $3, 0, $3) RETURNING uid`, purchaseInfo.Json(), cartUID, price).Scan(&purchaseUID)
	if err != nil {
		release()
		return "", utils.Tag_err("cpk7", err)
	}
	// Odeme sitenin disinda (LiqPay linki); siparis odenmis sayilir ki etkinlik her paket gibi calissin.
	if _, err = db.Db().Exec(`UPDATE purchases SET provider_id = 'custom:' || uid::text WHERE uid = $1 AND provider_id IS NULL`, purchaseUID); err != nil {
		release()
		return "", utils.Tag_err("cpk8", err)
	}
	if err = settleCartItems(cartUID, []byte(purchaseInfo.Json())); err != nil {
		release()
		return "", utils.Tag_err("cpk9", err)
	}
	eventUID, err = openPurchasedEvent(userUID, purchaseUID)
	if err != nil {
		release()
		return "", utils.Tag_err("cpk10", err)
	}
	if _, err = db.Db().Exec(`UPDATE custom_package_links SET purchase_uid = $2, event_uid = $3 WHERE uid = $1`, linkUID, purchaseUID, eventUID); err != nil {
		// Etkinlik acildi; baglanti yazilamadiysa yalniz admin listesindeki etkinlik linki eksik kalir.
		fmt.Printf("[custom_package] WARN link=%s event=%s not recorded: %v\n", linkUID, eventUID, err)
		err = nil
	}
	fmt.Printf("[custom_package] claimed link=%s product=%s user=%s purchase=%s event=%s\n", linkUID, productID, userUID, purchaseUID, eventUID)
	return eventUID, nil
}

func sendCustomPackageClaimError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errCustomPackageNotFound):
		_ = networkutils.SendErrorJSON(w, http.StatusNotFound, "NOT_FOUND", "this link is not valid")
	case errors.Is(err, errCustomPackageTaken):
		_ = networkutils.SendErrorJSON(w, http.StatusConflict, "ALREADY_USED", "this package has already been activated")
	case errors.Is(err, errCustomPackageRevoked):
		_ = networkutils.SendErrorJSON(w, http.StatusGone, "LINK_CANCELLED", "this link has been cancelled")
	default:
		fmt.Println("[custom_package] claim error:", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func customPackageGoto(w http.ResponseWriter, eventUID string) {
	packed, err := utils.UUID.PackUUID(eventUID)
	if err != nil {
		http.Error(w, utils.Tag_err("cpk11", err).Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
	w.Write([]byte("goto:/event/" + packed))
}

// Claim, POST /api/custom-package/{token}/claim (giris yapmis host). Basarida 201 "goto:/event/<uid>".
func (cp custom_package_routes_typ) Claim(w http.ResponseWriter, r *http.Request) {
	claims, ok := r.Context().Value("claims").(auth.TokenClaims)
	if !ok || claims.UserUID == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	eventUID, err := claimCustomPackage(mux.Vars(r)["token"], claims.UserUID)
	if err != nil {
		sendCustomPackageClaimError(w, err)
		return
	}
	customPackageGoto(w, eventUID)
}

// SignupClaim, POST /auth/custom-package/{token}/signup: hesabi olmayan musteri icin hesap + paket tek adimda
// (free kayitla ayni form). Bu e-postayla hesap varsa 409 ACCOUNT_EXISTS: musteri giris yapip linke doner.
func (cp custom_package_routes_typ) SignupClaim(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, code, message string) {
		_ = networkutils.SendErrorJSON(w, status, code, message)
	}
	if !signupFreeAllowed(auth.GetClientIP(r), time.Now()) {
		fail(http.StatusTooManyRequests, "TOO_MANY_ATTEMPTS", "too many sign ups from this network, try again later")
		return
	}
	token := mux.Vars(r)["token"]

	link, err := loadCustomPackageLink(token)
	if err != nil {
		fail(http.StatusNotFound, "NOT_FOUND", "this link is not valid")
		return
	}
	if link.claimed {
		fail(http.StatusConflict, "ALREADY_USED", "this package has already been activated")
		return
	}
	if link.revoked {
		fail(http.StatusGone, "LINK_CANCELLED", "this link has been cancelled")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		fail(http.StatusBadRequest, "INVALID_INPUT", "invalid request")
		return
	}
	var in signupFreeReq
	if json.Unmarshal(body, &in) != nil {
		fail(http.StatusBadRequest, "INVALID_INPUT", "invalid request")
		return
	}
	in.Email = strings.TrimSpace(in.Email)
	in.Name = strings.TrimSpace(in.Name)
	at := strings.Index(in.Email, "@")
	switch {
	case in.Email == "" || in.Name == "" || in.Password == "":
		fail(http.StatusBadRequest, "INVALID_INPUT", "email, name, and password are required")
		return
	case at < 1 || at == len(in.Email)-1 || strings.ContainsAny(in.Email, " \t\r\n"):
		fail(http.StatusBadRequest, "INVALID_INPUT", "invalid email")
		return
	case in.Password != in.ConfirmPassword:
		fail(http.StatusBadRequest, "INVALID_INPUT", "passwords do not match")
		return
	case !in.Agreed:
		fail(http.StatusBadRequest, "INVALID_INPUT", "you must agree to the terms and conditions")
		return
	}

	exists, err := emailHasAccount(in.Email)
	if err != nil {
		http.Error(w, utils.Tag_err("cps1", err).Error(), http.StatusInternalServerError)
		return
	}
	if exists {
		fail(http.StatusConflict, "ACCOUNT_EXISTS", "an account with this email already exists, please sign in")
		return
	}

	hashedPassword, err := mycrypto.HashPassword(in.Password)
	if err != nil {
		http.Error(w, utils.Tag_err("cps2", err).Error(), http.StatusInternalServerError)
		return
	}
	userUID, err := dbscripts.CreateUser(in.Name, in.Email, "password", hashedPassword, true)
	if err != nil {
		fmt.Println("[custom_package] signup create user:", err)
		fail(http.StatusConflict, "ACCOUNT_EXISTS", "an account with this email already exists, please sign in")
		return
	}

	eventUID, err := claimCustomPackage(token, userUID)
	if err != nil {
		// Hesap acildi ama paket alinamadi (ayni anda baskasi aldi): musteri yine de giris yapmis olsun,
		// talep sayfasi durumu gosterir.
		if _, _, authErr := auth.Authorize(w, r, "auth", userUID, ""); authErr != nil {
			fmt.Println("[custom_package] signup authorize:", authErr)
		}
		sendCustomPackageClaimError(w, err)
		return
	}
	if _, _, err = auth.Authorize(w, r, "auth", userUID, ""); err != nil {
		http.Error(w, utils.Tag_err("cps3", err).Error(), http.StatusInternalServerError)
		return
	}
	customPackageGoto(w, eventUID)
}
