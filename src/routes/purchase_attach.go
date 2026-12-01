package routes

import (
	"fmt"
	"membox-serv/src/auth"
	db "membox-serv/src/db_layer"
	"net/http"
	"strings"
	"sync"

	"github.com/huandu/go-sqlbuilder"
)

// attachPurchaseToSignedInBuyer, odenmis yeni paket siparisini istegi yapan giris yapmis hesaba
// baglar ve etkinligini acar; acilan (ya da daha once acilmis) etkinligin uid'ini doner.
// Kosullar saglanmazsa ok=false doner ve cagiran eski yola (kayit linki ekrani) duser.
//
// Neden (Fatih 28 Kasim, video): giris yapmis host yeni paket alinca odeme sonrasi ekran yine
// "kayit linki gonderildi / Sign up now" diyordu; etkinlik ancak linke tiklayip ayni hesapla tekrar
// giris yapinca (Attach) aciliyordu. Linke tiklamayan host yeni etkinligini listesinde gormuyordu.
//
// Nasil: Authorization'daki hesap token'i (role=auth) dogrulanir, hesabin e-postasi siparisin
// e-postasiyla ayni olmali (Attach'teki "email does not match token" kurali; parolanin yerini gecerli
// oturum tutar). Siparis icin etkinlik zaten varsa ve bu hesap yoneticisiyse o etkinlik doner;
// baska birine aitse ya da silinmisse dokunulmaz. Siparis baska bir hesaba baglanmissa dokunulmaz.
// Odemenin dogrulanmis olmasi cagiranin (PurchaseStatus) sorumlulugundadir.
func attachPurchaseToSignedInBuyer(r *http.Request, purchaseUID, purchaseEmail string) (eventUID string, ok bool) {
	userUID, ok := signedInAccountForEmail(r, purchaseEmail)
	if !ok {
		return "", false
	}
	return attachPurchaseToAccount(userUID, purchaseUID)
}

// signedInAccountForEmail, istegin hesap token'i (role=auth) gecerliyse ve hesabin e-postasi
// verilen e-postayla ayniysa hesabin uid'ini doner.
func signedInAccountForEmail(r *http.Request, email string) (userUID string, ok bool) {
	tokenStr, err := auth.GetToken(r)
	if err != nil {
		return "", false
	}
	claims, err := auth.ValidateToken(tokenStr, auth.GetClientIP(r))
	if err != nil || claims.Role != "auth" || claims.UserUID == "" {
		return "", false
	}
	if !accountMailIs(claims.UserUID, email) {
		return "", false
	}
	return claims.UserUID, true
}

// accountMailIs, hesabin e-postasi verilen e-postayla ayni mi (buyuk/kucuk harf, bosluk yok sayilir).
func accountMailIs(userUID, email string) bool {
	userSB := sqlbuilder.NewSelectBuilder()
	userSB.Select("COALESCE(mail, '')").From("users").Where(userSB.Equal("uid", userUID))
	userRes, err := db.Query_one(userSB)
	if err != nil {
		return false
	}
	accountMail := strings.TrimSpace(string(userRes[0]))
	return accountMail != "" && strings.EqualFold(accountMail, strings.TrimSpace(email))
}

// attachPurchaseToAccount, odenmis yeni paket siparisinin etkinligini hesaba acar (ya da bu hesabin
// zaten acilmis etkinligini doner). Hesap/e-posta eslesmesi ve odemenin dogrulanmasi cagiranindir.
// Cagiranlar: PurchaseStatus ve 0 TL siparis (istekteki token ile), LiqPay bildirimi (siparis
// acilirken kaydedilen attach_user_uid ile; alici siteye donmese de etkinlik acilir, Fatih 30 Kasim).
//
// attachMu: LiqPay bildirimi ile bekleme sayfasinin yoklamasi ayni anda gelebilir; ikisi de "etkinlik
// yok" gorup iki etkinlik acmasin diye kontrol + acma tek seferde yapilir (serv tek surec).
var attachMu sync.Mutex

func attachPurchaseToAccount(userUID, purchaseUID string) (eventUID string, ok bool) {
	attachMu.Lock()
	defer attachMu.Unlock()

	// Siparis baska bir hesaba baglanmissa (buyer_uid) dokunma.
	buyerSB := sqlbuilder.NewSelectBuilder()
	buyerSB.Select("COALESCE(buyer_uid::text, '')").From("purchases").Where(buyerSB.Equal("uid", purchaseUID))
	buyerRes, err := db.Query_one(buyerSB)
	if err != nil {
		return "", false
	}
	if buyer := string(buyerRes[0]); buyer != "" && !strings.EqualFold(buyer, userUID) {
		return "", false
	}

	// Etkinlik zaten acilmis mi (kayit linki, onceki yoklama ya da admin)? Silinmis olan da sayilir:
	// cop kutusundaki etkinligin yerine yenisi acilmaz.
	eventSB := sqlbuilder.NewSelectBuilder()
	eventSB.Select("uid", "(deleted_at IS NULL)::text",
		fmt.Sprintf("(%s = ANY(admins))::text", eventSB.Var(userUID))).
		From("events").Where(eventSB.Equal("purchase_uid", purchaseUID)).
		OrderBy("created_at").Desc().Limit(1)
	existing, qErr := db.Query_one(eventSB)
	if qErr == nil && len(existing) > 0 && string(existing[0]) != "" {
		if string(existing[1]) == "true" && string(existing[2]) == "true" {
			return string(existing[0]), true
		}
		return "", false
	}
	// "empty row" disindaki hata (baglanti vb.): etkinlik var mi bilinmiyor, ikinci etkinlik acma.
	if qErr != nil && qErr.Error() != "empty row" {
		fmt.Printf("[purchase] attach check failed: purchase=%s err=%v\n", purchaseUID, qErr)
		return "", false
	}

	eventUID, err = openPurchasedEvent(userUID, purchaseUID)
	if err != nil {
		fmt.Printf("[purchase] attach to signed-in buyer failed: purchase=%s user=%s err=%v\n", purchaseUID, userUID, err)
		return "", false
	}
	fmt.Printf("[purchase] attached to signed-in buyer: purchase=%s user=%s event=%s\n", purchaseUID, userUID, eventUID)
	return eventUID, true
}
