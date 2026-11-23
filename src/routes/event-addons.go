package routes

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	db "membox-serv/src/db_layer"
	dbscripts "membox-serv/src/db_scripts"
	"membox-serv/src/env"
	"membox-serv/src/mycrypto"
	networkutils "membox-serv/src/network_utils"
	"membox-serv/src/payments"
	"membox-serv/src/types"
	"membox-serv/src/utils"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/huandu/go-sqlbuilder"
)

// Sonradan ek urun (add-on) satin alma (Fatih, 20 Kasim 2026 10:44): her ucretli etkinlik, dijital ve
// fiziksel ekleri etkinlik panelinden sonradan alabilir. Free paket alamaz, yukseltince alabilir.
//
//	GET  /api/event/{eventPackedUid}/addons  -> etkinlige satilabilen ekler
//	POST /api/event/{eventPackedUid}/addons  -> secilen ekler icin odeme acar
//
// Siparis paket yukseltmesi gibi etkinlige baglidir (purchases.event_uid). Dogrulanmis odeme
// bildiriminde apply_event_upgrade siparisi "uygulandi" isaretler (27-event-addons.sql), sonra
// settleCartItems fiziksel kalemleri admin-action'a alir ve Nova Poshta irsaliyesini acar
// (payment-cb.go). Ozellikler (ornegin advertorial = reklam alani) features.go / event_tier.go'da
// uygulanmis siparislerden okunur; ekler "Your add-ons" kutusunda (orders.go GetMyOrder) gorunur.

type eventAddonsReq struct {
	Items      []upgradeItem `json:"items"`
	ProviderID string        `json:"provider_id"`
	Phone      string        `json:"phone"`
	// product_id -> config alanlarinin JSON metni (checkout ile ayni bicim, design_id dahil)
	BuyerConfigs    map[string]string `json:"buyer_configs"`
	ShippingAddress *types.Js_object  `json:"shipping_address"`
}

var addonProductKeys = []string{
	"id", "price", "options", "priority", "fullfillment_type", "granted_features", "is_add_on", "is_enabled",
	"display_name_en", "display_name_uk", "display_description_en", "display_description_uk",
	"display_bullets_en", "display_bullets_uk",
}

// addonHiddenForEvent, dijital bir ekin etkinlige satilmamasi gereken durumlar:
//   - verdigi ozelliklerin hepsi etkinlikte zaten var (Premium'un reklam alani, ucretli paketlerin sesli mesaji);
//     musteri: "premium already has reklam zone. No need to show it"
//   - reklam alani (4) AddMoments reklamli pakete (5, ozel paketler) satilmaz; ilk sipariste de ayni kural
//     (purchase_rules.go Special_package_with_ad_zone).
//
// Fiziksel ekler (pano, afis) her zaman satilir: urun basili teslim edilir, ozellik id'si onlar icin anlamsiz.
func addonHiddenForEvent(fulfillment string, granted []int, eventFeatures []int) bool {
	if fulfillment == "physical" || len(granted) == 0 {
		return false
	}
	if slices.Contains(granted, dbscripts.FeatureAdvertorial) && slices.Contains(eventFeatures, dbscripts.FeatureAddmomentsAds) {
		return true
	}
	for _, f := range granted {
		if !slices.Contains(eventFeatures, f) {
			return false
		}
	}
	return true
}

// addonProduct, acik bir ek urun: /api/products bicimindeki kaydi ve gizleme kurali icin alanlari.
type addonProduct struct {
	payload     types.Js_object
	fulfillment string
	granted     []int
}

// enabledAddonProducts, satilabilen acik ek urunler (yukseltme urunleri haric), onceligine gore.
func enabledAddonProducts() (products []addonProduct, err error) {
	products = []addonProduct{}
	sb := sqlbuilder.NewSelectBuilder()
	sb.Select(addonProductKeys...).From("products")
	sb.Where("is_add_on", sb.Equal("is_enabled", true), "options->>'upgrade_kind' IS NULL",
		sb.In("fullfillment_type", "digital", "physical"))
	sb.OrderByAsc("priority")
	rows, err := db.Query_all(sb)
	if err != nil {
		err = utils.Tag_err("ead3", err)
		return
	}
	for _, row := range rows {
		payload, convErr := productRowToPayload(row, addonProductKeys, []string{"options"}, []string{"granted_features"}, []string{"is_add_on", "is_enabled"})
		if convErr != nil {
			err = utils.Tag_err("ead4", convErr)
			return
		}
		granted, _ := payload["granted_features"].([]int)
		products = append(products, addonProduct{payload: payload, fulfillment: string(row[4]), granted: granted})
	}
	return
}

// addonsForFeatures, ozellikleri features olan bir etkinlige satilabilen ekler (addonHiddenForEvent kurali).
func addonsForFeatures(products []addonProduct, features []int) []types.Js_object {
	options := []types.Js_object{}
	for _, product := range products {
		if !addonHiddenForEvent(product.fulfillment, product.granted, features) {
			options = append(options, product.payload)
		}
	}
	return options
}

// eventAddonOptions, etkinlige satilabilen ekleri /api/products ile ayni bicimde, onceligine gore doner.
// canBuy=false ise (free paket) liste bos.
func eventAddonOptions(eventUID string) (current string, canBuy bool, options []types.Js_object, err error) {
	options = []types.Js_object{}
	current, err = dbscripts.Event_tier(eventUID)
	if err != nil {
		err = utils.Tag_err("ead1", err)
		return
	}
	if current == "free" {
		return
	}
	canBuy = true

	features, err := eventFeatures(eventUID)
	if err != nil {
		err = utils.Tag_err("ead2", err)
		return
	}
	products, err := enabledAddonProducts()
	if err != nil {
		return
	}
	options = addonsForFeatures(products, features)
	return
}

// packageUpgradeAddonOptions, paket yukseltmesiyle ayni odemede satilabilen ekler (Fatih 23 Kasim 2026,
// "Option 2": free paketten yukseltirken paketi secince ekler gelir). Etkinlik hedef pakete gecmis gibi
// hesaplanir: hedef paketin ozellikleri + etkinlikte zaten olan eklerin ozellikleri; gecerli paketin
// ozellikleri sayilmaz (free'nin AddMoments reklami yukseltmeyle gider, event_tier.go). Boylece Premium'a
// reklam alani, ozel paketlere (AddMoments reklamli) reklam alani, hicbir ucretli pakete sesli mesaj
// satilmaz. products bos ise acik ek urunler burada okunur.
func packageUpgradeAddonOptions(eventUID string, target dbscripts.PackageInfo, products []addonProduct) (options []types.Js_object, err error) {
	options = []types.Js_object{}
	if target.ID == "" || target.ID == "free" {
		return
	}
	addonFeatures, err := eventAddonFeatures(eventUID)
	if err != nil {
		err = utils.Tag_err("ead5", err)
		return
	}
	if products == nil {
		if products, err = enabledAddonProducts(); err != nil {
			return
		}
	}
	features := append(append([]int{}, target.Features...), addonFeatures...)
	options = addonsForFeatures(products, features)
	return
}

// addonSelection, istekteki ek urun kalemlerini satilabilen seceneklerle eslestirir (sonradan ek urun ve
// yukseltmeyle birlikte ek urun ayni kurallarla). Hata kodu bos degilse istek reddedilir:
// ADDON_NOT_OFFERED (409) ya da ADDONS_INVALID (400).
func addonSelection(items []upgradeItem, options []types.Js_object, ukrainian bool) (quantities map[string]int, total float64, hasPhysical bool, names []string, code string, msg string) {
	byID := map[string]types.Js_object{}
	for _, option := range options {
		id, _ := option["id"].(string)
		byID[id] = option
	}
	quantities = map[string]int{}
	for _, item := range items {
		option, offered := byID[item.ProductID]
		if !offered {
			return nil, 0, false, nil, "ADDON_NOT_OFFERED", "this add-on is not offered for the event: " + item.ProductID
		}
		if _, dup := quantities[item.ProductID]; dup {
			return nil, 0, false, nil, "ADDONS_INVALID", "each add-on can be listed once"
		}
		if item.Quantity < 1 || item.Quantity > maxUpgradeQuantity {
			return nil, 0, false, nil, "ADDONS_INVALID", fmt.Sprintf("quantity must be between 1 and %d", maxUpgradeQuantity)
		}
		quantities[item.ProductID] = item.Quantity
		price, _ := strconv.ParseFloat(fmt.Sprint(option["price"]), 64)
		total += price * float64(item.Quantity)
		if option["fullfillment_type"] == "physical" {
			hasPhysical = true
		}
		name, _ := option["display_name_en"].(string)
		if nameUK, _ := option["display_name_uk"].(string); ukrainian && nameUK != "" {
			name = nameUK
		}
		if name == "" {
			name = item.ProductID
		}
		if item.Quantity > 1 {
			name += fmt.Sprintf(" × %d", item.Quantity)
		}
		names = append(names, name)
	}
	return quantities, total, hasPhysical, names, "", ""
}

// selectedAddonConfigs, yalniz secilen urunlerin ayarlarini (checkout bicimi, JSON metni) birakir.
// Gecersiz JSON varsa urun id'si badID'de doner.
func selectedAddonConfigs(buyerConfigs map[string]string, quantities map[string]int) (configs map[string]string, badID string) {
	configs = map[string]string{}
	for id, cfg := range buyerConfigs {
		if _, selected := quantities[id]; selected && strings.TrimSpace(cfg) != "" {
			if !json.Valid([]byte(cfg)) {
				return nil, id
			}
			configs[id] = cfg
		}
	}
	return configs, ""
}

// GET /api/event/{eventPackedUid}/addons
func (ur upgrade_routes_typ) AddonOptions(w http.ResponseWriter, r *http.Request) {
	eventUID, _, ok := upgradeEventFromRequest(w, r)
	if !ok {
		return
	}
	current, canBuy, options, err := eventAddonOptions(eventUID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	windowOpen, err := dbscripts.Event_upgrade_window_open(eventUID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	networkutils.SendJson(types.Js_object{
		"current_package": current,
		// false: free paket, once yukseltmeli
		"can_buy":     canBuy,
		"window_open": windowOpen,
		"options":     options,
	}, w)
}

// validShippingAddress, Nova Poshta irsaliyesinin istedigi alanlar (V2Checkout AddressModal ile ayni).
func validShippingAddress(addr *types.Js_object) bool {
	if addr == nil {
		return false
	}
	for _, key := range []string{"full_name", "phone", "city_ref", "warehouse_ref"} {
		value, _ := (*addr)[key].(string)
		if strings.TrimSpace(value) == "" {
			return false
		}
	}
	return true
}

// POST /api/event/{eventPackedUid}/addons
// Body: {"items": [{"product_id": "welcome_board", "quantity": 1}], "buyer_configs": {"welcome_board": "{...}"},
//
//	"shipping_address": {...}, "phone": "+380...", "provider_id": "liqpay"}
//
// Cevap odeme saglayicisinin formu (/api/purchase ve /upgrade ile ayni bicim).
func (ur upgrade_routes_typ) AddonPurchase(w http.ResponseWriter, r *http.Request) {
	eventUID, claims, ok := upgradeEventFromRequest(w, r)
	if !ok {
		return
	}

	var err error
	var stat_code int
	defer func() {
		if err != nil {
			if stat_code == 0 {
				stat_code = http.StatusInternalServerError
			}
			http.Error(w, err.Error(), stat_code)
		}
	}()

	body, err := io.ReadAll(r.Body)
	if err != nil {
		err = utils.Tag_err("eap1", err)
		stat_code = http.StatusBadRequest
		return
	}
	var req eventAddonsReq
	if err = json.Unmarshal(body, &req); err != nil {
		err = errors.New("invalid request body")
		stat_code = http.StatusBadRequest
		return
	}
	if req.ProviderID == "" {
		req.ProviderID = "liqpay"
	}
	provider, found := payments.PaymentProviders[req.ProviderID]
	if !found {
		err = errors.New("unknown payment provider")
		stat_code = http.StatusBadRequest
		return
	}
	phone, phoneOK := normalizeContactPhone(req.Phone)
	if !phoneOK {
		_ = networkutils.SendErrorJSON(w, http.StatusBadRequest, "INVALID_PHONE", "invalid phone number")
		return
	}

	windowOpen, err := dbscripts.Event_upgrade_window_open(eventUID)
	if err != nil {
		return
	}
	if !windowOpen {
		_ = networkutils.SendErrorJSON(w, http.StatusConflict, "UPGRADE_WINDOW_CLOSED", dbscripts.ErrUpgradeWindowClosed.Error())
		return
	}

	_, canBuy, options, err := eventAddonOptions(eventUID)
	if err != nil {
		return
	}
	if !canBuy {
		_ = networkutils.SendErrorJSON(w, http.StatusConflict, "ADDONS_FREE_PACKAGE", "upgrade the free package to buy add-ons")
		return
	}
	if len(req.Items) == 0 {
		_ = networkutils.SendErrorJSON(w, http.StatusBadRequest, "ADDONS_EMPTY", "no add-on selected")
		return
	}

	ukrainian := strings.HasPrefix(strings.ToLower(r.Header.Get("Accept-Language")), "uk")
	quantities, total, hasPhysical, names, code, msg := addonSelection(req.Items, options, ukrainian)
	if code == "ADDON_NOT_OFFERED" {
		_ = networkutils.SendErrorJSON(w, http.StatusConflict, code, msg)
		return
	}
	if code != "" {
		_ = networkutils.SendErrorJSON(w, http.StatusBadRequest, code, msg)
		return
	}
	if total <= 0 {
		_ = networkutils.SendErrorJSON(w, http.StatusBadRequest, "ADDONS_INVALID", "the order total must be above 0")
		return
	}
	if hasPhysical && !validShippingAddress(req.ShippingAddress) {
		_ = networkutils.SendErrorJSON(w, http.StatusBadRequest, "SHIPPING_ADDRESS_REQUIRED", "a delivery address is required for printed add-ons")
		return
	}

	// Yalniz secilen urunlerin ayari saklanir.
	configs, badID := selectedAddonConfigs(req.BuyerConfigs, quantities)
	if badID != "" {
		_ = networkutils.SendErrorJSON(w, http.StatusBadRequest, "ADDONS_INVALID", "invalid add-on settings: "+badID)
		return
	}

	userSB := sqlbuilder.NewSelectBuilder()
	userSB.Select("COALESCE(mail, '')").From("users").Where(userSB.Equal("uid", claims.UserUID))
	userRow, err := db.Query_one(userSB)
	if err != nil {
		err = utils.Tag_err("eap2", err)
		return
	}
	email := string(userRow[0])

	cart := types.Cart{}
	cartUID, cartItems, err := cart.InsertQuantityMapWithConfigs(quantities, configs)
	if err != nil {
		if types.IsQuantityRuleError(err) {
			stat_code = http.StatusUnprocessableEntity
		}
		err = utils.Tag_err("eap3", err)
		return
	}
	productIDs := []string{}
	for id := range quantities {
		productIDs = append(productIDs, id)
	}
	productSB := sqlbuilder.NewSelectBuilder()
	productSB.Select("uid", "price").From("products").Where(productSB.In("id", db.Interface_ar(productIDs)...))
	products, err := db.Query_all(productSB)
	if err != nil {
		err = utils.Tag_err("eap4", err)
		return
	}
	if err = snapshotCartItemPrices(cartUID, cartItems, products); err != nil {
		err = utils.Tag_err("eap5", err)
		return
	}

	addonInfo := types.Js_object{}
	for id, quantity := range quantities {
		addonInfo[id] = quantity
	}
	purchaseInfo := types.Js_object{"email": email, "addons": addonInfo}
	if phone != "" {
		purchaseInfo["phone"] = phone
	}
	if hasPhysical {
		purchaseInfo["shipping_address"] = req.ShippingAddress
	}
	ib := sqlbuilder.NewInsertBuilder()
	ib.InsertInto("purchases")
	ib.Cols("purchase_info", "cart_uid", "provider", "buyer_uid", "event_uid", "gross_total", "discount_amount", "net_total")
	ib.Values(purchaseInfo.Json(), cartUID, provider.Name, claims.UserUID, eventUID, total, 0, total)
	ib.SQL("RETURNING uid")
	res, err := db.Query_one(ib)
	if err != nil {
		err = utils.Tag_err("eap6", err)
		return
	}
	purchaseUID := string(res[0])

	packedPurchaseUID, err := utils.UUID.PackUUID(purchaseUID)
	if err != nil {
		err = utils.Tag_err("eap7", err)
		return
	}
	encPackedPurchaseUID, err := mycrypto.Encrypt(packedPurchaseUID, []byte(env.Env().PaymentSecret))
	if err != nil {
		err = utils.Tag_err("eap8", err)
		return
	}
	fmt.Printf("[addons.purchase] event=%s user=%s items=%v purchase=%s amount=%.2f\n",
		eventUID, claims.UserUID, quantities, purchaseUID, total)

	err = provider.OpenPayment(w, r, payments.PaymentRequest{
		Currency:               "UAH",
		Addcomission_to_amount: true,
		Note:                   "Addmoments: " + strings.Join(names, ", "),
		Amount:                 total,
		Name:                   email,
		ReferenceNo:            encPackedPurchaseUID,
	})
}

// eventOrderReturnURL, etkinlige bagli siparisin (yukseltme ya da ek urun) odemesinden sonra hostun
// dondugu panel; ek urun siparisinde ?addons=done, yukseltmede ?upgrade=done bildirimi, ekli paket
// yukseltmesinde ikisi birden (panoda iki bildirim de cikar).
func eventOrderReturnURL(eventUID string, purchaseInfo types.Js_object) string {
	_, isAddons := purchaseInfo["addons"]
	_, isUpgrade := purchaseInfo["upgrade"]
	if !isAddons {
		return upgradeReturnURL(eventUID, true)
	}
	packed, err := utils.UUID.PackUUID(eventUID)
	if err != nil {
		return "/events"
	}
	if isUpgrade {
		return "/event/" + packed + "?upgrade=done&addons=done"
	}
	return "/event/" + packed + "?addons=done"
}
