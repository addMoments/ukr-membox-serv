package routes

import (
	"encoding/json"
	"fmt"
	db "membox-serv/src/db_layer"
	dbscripts "membox-serv/src/db_scripts"
	"membox-serv/src/env"
	"membox-serv/src/mycrypto"
	"membox-serv/src/payments"
	"membox-serv/src/types"
	"membox-serv/src/utils"
	"net/http"
	"strings"

	"github.com/huandu/go-sqlbuilder"
)

type payment_cb_routes_typ struct{}

var PaymentCBRoutes payment_cb_routes_typ

func (rfrnc payment_cb_routes_typ) Payment_cb(w http.ResponseWriter, r *http.Request, paymentRes payments.PaymentRes, pt payments.PaymentToken) {
	var redr_url string
	var err error
	var stat_code int

	defer (func() {
		if err != nil {
			// Hata loglanir: pcb4 (provider_id UNIQUE ihlali) 17 Nisan - 23 Kasim 2026 arasi hic gorunmeden 500 dondu.
			fmt.Printf("[payment_cb] ERROR: provider=%s status=%s provider_id=%s err=%v\n", paymentRes.Provider, paymentRes.Status, paymentRes.ProviderId, err)
			if stat_code == 0 {
				stat_code = 500
			}
			http.Error(w, err.Error(), stat_code)
			return
		}

		// LiqPay sunucu bildirimi (server_url POST'u): karsida tarayici yok, alici result_url ile
		// bekleme sayfasina doner. 200 almayan LiqPay ayni bildirimi saatlerce ~8 kez tekrar
		// gonderiyordu, cunku burasi her bildirime 308 yonlendirme donuyordu (23 Kasim 2026).
		if paymentRes.ServerNotice {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("ok"))
			return
		}

		if stat_code == 0 {
			stat_code = http.StatusPermanentRedirect
		}

		http.Redirect(w, r, redr_url, stat_code)
	})()

	fmt.Println(pt.ReferenceNo)

	packedPurchaseUID, err := mycrypto.Decrypt(pt.ReferenceNo, []byte(env.Env().PaymentSecret))
	if err != nil {
		err = fmt.Errorf("pcb1 | invalid reference no" + err.Error())
		return
	}

	fmt.Println("pt.Status", pt.Status)

	if pt.Status != "success" {
		fmt.Println("payment failed")
		msgScreen := types.MessageScreen{
			Title:   "Payment Failed!",
			Message: "There was an error processing your payment.",
			Subtext: "If your card has been charged, please contact support with your transaction ID. Hold onto your transaction ID.",
			Buttons: []types.MessageScreenButton{
				{Text: "Contact Support", Href: "/contact"},
				{Text: "Try Again", Href: "/checkout"},
			},
			Warning: "Transaction ID: " + packedPurchaseUID,
			Image:   "https://addmoments.com.ua/ui/assets/err.svg",
		}

		encodedMsgScreen, err := msgScreen.Encode()
		if err != nil {
			err = utils.Tag_err("pcb8", err)
			return
		}
		redr_url = "/notice/" + encodedMsgScreen
		fmt.Println("redr_url", redr_url)
		return
	}

	purchaseUID, err := utils.UUID.UnpackUUID(packedPurchaseUID)
	if err != nil {
		err = fmt.Errorf("pcb2 | invalid reference no" + err.Error())
		return
	}

	sb := sqlbuilder.NewSelectBuilder()
	sb.Select("buyer_uid", "purchase_info", "cart_uid", "provider_id", "promo_code_uid", "COALESCE(event_uid::text, '')").From("purchases").Where(
		sb.Equal("uid", purchaseUID),
	)
	res, err := db.Query_one(sb)
	if err != nil {
		err = utils.Tag_err("pcb3", err)
		return
	}
	purchaseInfo := types.Js_object{}
	err = json.Unmarshal(res[1], &purchaseInfo)
	if err != nil {
		err = utils.Tag_err("pcb5", err)
		return
	}

	providerID := string(res[3])
	promoCodeUID := string(res[4])
	// Bos degilse bu bir yukseltme siparisi (Excel 2.18): mevcut etkinlige bagli, kayit linki yok.
	upgradeEventUID := string(res[5])
	// Odeme daha once dogrulanip yazildi mi ("failed:" kaydi odeme sayilmaz).
	paidBefore := providerID != "" && !strings.HasPrefix(providerID, "failed:")

	// Ara durum (wait_secure, 3ds_verify, ...): hicbir sey yazilmaz, siparis beklemede kalir; LiqPay
	// ardindan success ya da failure gonderir.
	if paymentRes.Outcome == payments.OutcomePending {
		fmt.Println("pcb | intermediate status, nothing written:", paymentRes.Status, "purchase:", purchaseUID)
		redr_url = "/checkout/pending/" + pt.ReferenceNo
		return
	}

	// Kesin basarisizlik: yalniz odenmemis siparise yazilir. Onceki bir basarisizligin ustune yazabilir
	// (alici LiqPay sayfasinda ikinci karti dener), odenmis siparisi asla bozmaz (reversed = iade).
	// Bekleme sayfasi "failed:" onekini gorup basarisizligi gosterir.
	if paymentRes.Outcome == payments.OutcomeFailed {
		redr_url = "/checkout/pending/" + pt.ReferenceNo
		if paidBefore {
			fmt.Println("pcb | failure after a recorded payment, order left as paid:", paymentRes.ProviderId, "purchase:", purchaseUID)
			return
		}
		fub := sqlbuilder.NewUpdateBuilder()
		fub.Update("purchases").Set(
			fub.Assign("provider_id", paymentRes.ProviderId),
			fub.Assign("provider", paymentRes.Provider),
		).Where(
			fub.Equal("uid", purchaseUID),
			fub.Or(fub.IsNull("provider_id"), fub.Like("provider_id", "failed:%")),
		)
		if failErr := db.Exec(fub); failErr != nil {
			err = utils.Tag_err("pcb4f", failErr)
			return
		}
		fmt.Println("pcb | failure recorded:", paymentRes.ProviderId, "purchase:", purchaseUID)
		return
	}

	if paidBefore && upgradeEventUID != "" {
		// Yukseltme zaten islendi; tarayici etkinlik sayfasina doner.
		redr_url = eventOrderReturnURL(upgradeEventUID, purchaseInfo)
		return
	}
	if paidBefore {
		// Already processed by a previous callback — skip DB writes but still
		// redirect the browser to the notice page (handles browser GET arriving after server POST)
		decEmail := purchaseInfo["email"].(string)
		pt.ReferenceNo = packedPurchaseUID
		pt.Status = "m:" + decEmail
		pt.Provider = "admt_payment"
		encPaymentTkn, encErr := pt.Encrypt(env.Env().PaymentSecret)
		if encErr != nil {
			stat_code = http.StatusOK
			return
		}
		server_url := "https://" + env.Env().ServRoot
		signup_url := server_url + "/signup/" + encPaymentTkn
		msgScreen := types.MessageScreen{
			Title:   "Payment Successful!",
			Message: "A signup link has been sent to user " + decEmail,
			Subtext: "Click the link in your inbox or the button below to sign up.",
			Buttons: []types.MessageScreenButton{
				{Text: "Sign up now", Href: signup_url},
			},
			Link:    signup_url,
			Warning: "Transaction ID: " + packedPurchaseUID,
			Image:   "https://addmoments.com.ua/ui/assets/checkmark.svg",
		}
		encodedMsgScreen, encErr := msgScreen.Encode()
		if encErr != nil {
			stat_code = http.StatusOK
			return
		}
		redr_url = "/notice/" + encodedMsgScreen
		return
	}

	// Ne: Tarayicidan gelen GET (browser_redirect) hicbir seyi "odendi" yapmaz; tarayici
	//     bekleme sayfasina gider, o sayfa PurchaseStatus'u yokluyor.
	// Neden: GET'te imzali LiqPay verisi yok, yalnizca odeme acilirken URL'ye yazilmis
	//        "success" durumu var. Bu URL (server_url) alicinin tarayicisina giden LiqPay
	//        verisinde gorunuyor; GET'i kabul etmek odemeden kayit linki aldiriyordu
	//        (2026-10-22). Odeme yalnizca imzasi dogrulanmis sunucu bildirimiyle islenir.
	if paymentRes.ProviderId == "browser_redirect" {
		// Odenmemis ya da basarisiz kaydedilmis siparis: bekleme sayfasi durumu kendisi gosterir.
		fmt.Println("pcb | browser_redirect without a verified payment, sending to the pending page")
		redr_url = "/checkout/pending/" + pt.ReferenceNo
		return
	}

	// Dogrulanmis odeme. Once basarisiz kaydedilmis siparisin de ustune yazar: alici ilk karti
	// reddedilince LiqPay sayfasinda baska kartla odeyebilir, bu odeme kaybolmamali. Esanli iki
	// success bildiriminden yalniz biri satir dondurur (digeri duplicate sayilir).
	ub := sqlbuilder.NewUpdateBuilder()
	fmt.Println("pcb | writing provider_id:", paymentRes.ProviderId, "for purchase:", purchaseUID, "previous:", providerID)
	ub.Update("purchases").Set(
		ub.Assign("provider_id", paymentRes.ProviderId),
		ub.Assign("provider", paymentRes.Provider),
	).Where(
		ub.Equal("uid", purchaseUID),
		ub.Or(ub.IsNull("provider_id"), ub.Like("provider_id", "failed:%")),
	)
	ub.SQL("RETURNING uid")
	updateRows, updateErr := db.Query_all(ub)
	if updateErr != nil {
		err = utils.Tag_err("pcb4", updateErr)
		return
	}
	if len(updateRows) == 0 {
		// provider_id doluysa bu duplicate callback'tir. Mevcut akisin idempotent
		// davranisini korumak icin DB yazimlarini ve promo usage artisini atlariz.
		fmt.Println("pcb | provider_id was already written, skipping duplicate callback")
		stat_code = http.StatusOK
		return
	}
	fmt.Println("pcb | provider_id written successfully")

	if promoCodeUID != "" && paymentRes.ProviderId != "browser_redirect" {
		// Promo kullanimini yalniz basarili odeme ilk kez islenirken artiriyoruz.
		// Duplicate callback'ler yukaridaki provider_id guard'i nedeniyle buraya ulasmaz.
		promoUB := sqlbuilder.NewUpdateBuilder()
		promoUB.Update("promo_codes").Set(
			promoUB.Assign("usage_count", sqlbuilder.Raw("usage_count + 1")),
		).Where(promoUB.Equal("uid", promoCodeUID))
		if promoErr := db.Exec(promoUB); promoErr != nil {
			err = utils.Tag_err("pcb4p", promoErr)
			return
		}
	}

	// Yukseltme siparisi: odeme dogrulandi (provider_id yukarida yazildi). Sepet, etkinlik
	// tarihleri ve upgrade_applied_at tek transaction'da apply_event_upgrade ile yazilir.
	// Hata olursa odeme kayitli kalir; admin siparis ekranindan yeniden uygulanir.
	if upgradeEventUID != "" {
		if _, applyErr := dbscripts.Apply_event_upgrade(purchaseUID); applyErr != nil {
			fmt.Printf("[upgrade.apply] ERROR: purchase=%s event=%s err=%v\n", purchaseUID, upgradeEventUID, applyErr)
			err = utils.Tag_err("pcbu1", applyErr)
			return
		}
		fmt.Printf("[upgrade.apply] purchase=%s event=%s applied\n", purchaseUID, upgradeEventUID)
		// Sonradan alinan ek urun siparisi (event-addons.go): fiziksel urunler admin-action'a gecer,
		// Nova Poshta irsaliyesi acilir. Yukseltme kalemleri dijital, durumlari degismez.
		if settleErr := settleCartItems(string(res[2]), res[1]); settleErr != nil {
			fmt.Printf("[upgrade.apply] settle ERROR: purchase=%s err=%v\n", purchaseUID, settleErr)
		}
		redr_url = eventOrderReturnURL(upgradeEventUID, purchaseInfo)
		return
	}

	decEmail, _ := purchaseInfo["email"].(string)
	redr_url, err = completeEventPurchase(string(res[2]), res[1], decEmail, packedPurchaseUID)
}

// completeEventPurchase, odemesi dogrulanmis (provider_id yazilmis) yeni etkinlik siparisini
// tamamlar: sepet satirlarinin durumlari, hazir fiziksel urunlerin Nova Poshta irsaliyesi, kayit
// linki e-postasi. Donen adres "Payment Successful" ekranidir. LiqPay bildirimi (Payment_cb) ve
// 0 TL siparis (Purchase, free paket / %100 promo, 13 Kasim 2026) ayni adimlari kullanir.
func completeEventPurchase(cartUID string, purchaseInfoRaw []byte, decEmail string, packedPurchaseUID string) (redr_url string, err error) {
	if decEmail == "" {
		err = fmt.Errorf("pcb5e | purchase has no email")
		return
	}

	if err = settleCartItems(cartUID, purchaseInfoRaw); err != nil {
		return
	}

	pt := payments.PaymentToken{
		ReferenceNo: packedPurchaseUID,
		Provider:    "admt_payment",
		Status:      "m:" + decEmail,
	}

	encPaymentTkn, err := pt.Encrypt(env.Env().PaymentSecret)
	if err != nil {
		err = fmt.Errorf("pcb6 | invalid reference no")
		return
	}

	server_url := "https://" + env.Env().ServRoot
	signup_url := server_url + "/signup/" + encPaymentTkn

	msgScreen := types.MessageScreen{
		Title:   "Payment Successful!",
		Message: "A signup link has been sent to user " + decEmail,
		Subtext: "Click the link in your inbox or the button below to sign up.",
		Buttons: []types.MessageScreenButton{
			{Text: "Sign up now", Href: signup_url},
		},
		Link:    signup_url,
		Warning: "Transaction ID: " + packedPurchaseUID,
		Image:   "https://addmoments.com.ua/ui/assets/checkmark.svg",
	}

	encodedMsgScreen, err := msgScreen.Encode()
	if err != nil {
		err = utils.Tag_err("pcb9", err)
		return
	}

	redr_url = "/notice/" + encodedMsgScreen

	fmt.Println("sending email to ", decEmail)
	emailErr := sendActivationMail(decEmail, signup_url)
	if emailErr != nil {
		fmt.Println("email send error (non-fatal): ", emailErr)
	}
	return
}

// settleCartItems, odemesi dogrulanmis siparisin sepet satirlarini ilerletir: dijital urunler
// 'purchased', alicinin ayarini girdigi fiziksel urunler 'admin-action' (Nova Poshta irsaliyesi
// arka planda), ayari eksik fiziksel urunler 'client-action'. completeEventPurchase ve free kayit
// (signup_free.go, 18 Kasim 2026) kullanir.
func settleCartItems(cartUID string, purchaseInfoRaw []byte) (err error) {
	var ub *sqlbuilder.UpdateBuilder

	// Get cart item uid, product_uid, fulfillment type, buyer_config and product options
	cartProductsSB := sqlbuilder.NewSelectBuilder()
	cartProductsSB.Select("ci.uid", "ci.product_uid", "p.fullfillment_type", "ci.buyer_config", "p.options").
		From("cart_items ci").
		Join("products p", "ci.product_uid = p.uid").
		Where(cartProductsSB.Equal("ci.cart_uid", cartUID))

	rows, err := db.Query_all(cartProductsSB)
	if err != nil {
		err = utils.Tag_err("pcb5a", err)
		return
	}

	type physicalConfiguredItem struct {
		cartItemUID    string
		buyerConfig    []byte
		productOptions []byte
	}

	digitalProdUids := []interface{}{}
	physicalConfiguredProdUids := []interface{}{}
	physicalConfiguredItems := []physicalConfiguredItem{}
	physicalPendingProdUids := []interface{}{}
	for _, row := range rows {
		cartItemUID := string(row[0])
		prodUID := string(row[1])
		fulfillmentType := string(row[2])
		buyerConfig := string(row[3])
		if fulfillmentType == "digital" {
			digitalProdUids = append(digitalProdUids, prodUID)
		} else if fulfillmentType == "physical" {
			// If buyer already filled config at checkout, go straight to admin-action
			if buyerConfig != "" && buyerConfig != "{}" {
				physicalConfiguredProdUids = append(physicalConfiguredProdUids, prodUID)
				physicalConfiguredItems = append(physicalConfiguredItems, physicalConfiguredItem{
					cartItemUID:    cartItemUID,
					buyerConfig:    row[3],
					productOptions: row[4],
				})
			} else {
				physicalPendingProdUids = append(physicalPendingProdUids, prodUID)
			}
		}
	}

	// Update digital products to 'purchased' status
	if len(digitalProdUids) > 0 {
		ub = sqlbuilder.NewUpdateBuilder()
		ub.Update("cart_items").Set(
			ub.Assign("status", "purchased"),
		).Where(
			ub.Equal("cart_uid", cartUID),
			ub.In("product_uid", digitalProdUids...),
		)
		err = db.Exec(ub)
		if err != nil {
			err = utils.Tag_err("pcb5b", err)
			return
		}
	}

	// Physical items that already have buyer config → admin-action (ready to fulfill)
	if len(physicalConfiguredProdUids) > 0 {
		ub = sqlbuilder.NewUpdateBuilder()
		ub.Update("cart_items").Set(
			ub.Assign("status", "admin-action"),
		).Where(
			ub.Equal("cart_uid", cartUID),
			ub.In("product_uid", physicalConfiguredProdUids...),
		)
		err = db.Exec(ub)
		if err != nil {
			err = utils.Tag_err("pcb5c", err)
			return
		}
	}

	// Auto-create NP waybills for physical items that are ready (non-fatal)
	if len(physicalConfiguredItems) > 0 {
		shippingAddr := shippingAddressFromPurchaseInfo(purchaseInfoRaw)
		for _, item := range physicalConfiguredItems {
			var bc map[string]interface{}
			json.Unmarshal(item.buyerConfig, &bc)
			var po map[string]interface{}
			json.Unmarshal(item.productOptions, &po)
			go tryCreateNPWaybill(item.cartItemUID, shippingAddr, bc, po)
		}
	}

	// Physical items without config → client-action (buyer must still configure)
	if len(physicalPendingProdUids) > 0 {
		ub = sqlbuilder.NewUpdateBuilder()
		ub.Update("cart_items").Set(
			ub.Assign("status", "client-action"),
		).Where(
			ub.Equal("cart_uid", cartUID),
			ub.In("product_uid", physicalPendingProdUids...),
		)
		err = db.Exec(ub)
		if err != nil {
			err = utils.Tag_err("pcb5d", err)
			return
		}
	}

	return nil
}

// completeFreePurchase, toplami 0 TL olan yeni etkinlik siparisini (free paket ya da %100 promo
// kodu) odeme saglayicisina gitmeden odenmis sayar: provider "free", provider_id "free:<uid>".
// Siparis ekranlari, raporlar ve kayit linki kontrolu (validateSignupToken) provider_id dolu ve
// "failed:" degilse odenmis kabul ettigi icin baska bir yere dokunmak gerekmiyor. Promo kullanim
// sayaci LiqPay bildirimindeki gibi bir kez artar.
func completeFreePurchase(purchaseUID, packedPurchaseUID, cartUID string, purchaseInfoRaw []byte, email, promoCodeUID string) (redr_url string, err error) {
	if err = recordFreePayment(purchaseUID, promoCodeUID); err != nil {
		return
	}
	return completeEventPurchase(cartUID, purchaseInfoRaw, email, packedPurchaseUID)
}

// recordFreePayment, 0 TL siparisi odenmis sayar (provider "free", provider_id "free:<uid>") ve
// promo kodu varsa kullanim sayacini bir artirir. Ayni siparis ikinci kez islenmez (pfr2).
func recordFreePayment(purchaseUID, promoCodeUID string) (err error) {
	ub := sqlbuilder.NewUpdateBuilder()
	ub.Update("purchases").Set(
		ub.Assign("provider_id", "free:"+purchaseUID),
		ub.Assign("provider", "free"),
	).Where(
		ub.Equal("uid", purchaseUID),
		ub.IsNull("provider_id"),
	)
	ub.SQL("RETURNING uid")
	rows, err := db.Query_all(ub)
	if err != nil {
		err = utils.Tag_err("pfr1", err)
		return
	}
	if len(rows) == 0 {
		err = fmt.Errorf("pfr2 | order %s was already processed", purchaseUID)
		return
	}

	if promoCodeUID != "" {
		promoUB := sqlbuilder.NewUpdateBuilder()
		promoUB.Update("promo_codes").Set(
			promoUB.Assign("usage_count", sqlbuilder.Raw("usage_count + 1")),
		).Where(promoUB.Equal("uid", promoCodeUID))
		if err = db.Exec(promoUB); err != nil {
			err = utils.Tag_err("pfr3", err)
			return
		}
	}
	return nil
}
