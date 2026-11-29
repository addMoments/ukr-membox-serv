package routes

import (
	"fmt"
	"membox-serv/src/auth"
	db "membox-serv/src/db_layer"
	"net/http"
	"strings"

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
	tokenStr, err := auth.GetToken(r)
	if err != nil {
		return "", false
	}
	claims, err := auth.ValidateToken(tokenStr, auth.GetClientIP(r))
	if err != nil || claims.Role != "auth" || claims.UserUID == "" {
		return "", false
	}

	userSB := sqlbuilder.NewSelectBuilder()
	userSB.Select("COALESCE(mail, '')").From("users").Where(userSB.Equal("uid", claims.UserUID))
	userRes, err := db.Query_one(userSB)
	if err != nil {
		return "", false
	}
	accountMail := strings.TrimSpace(string(userRes[0]))
	if accountMail == "" || !strings.EqualFold(accountMail, strings.TrimSpace(purchaseEmail)) {
		return "", false
	}

	// Siparis baska bir hesaba baglanmissa (buyer_uid) dokunma.
	buyerSB := sqlbuilder.NewSelectBuilder()
	buyerSB.Select("COALESCE(buyer_uid::text, '')").From("purchases").Where(buyerSB.Equal("uid", purchaseUID))
	buyerRes, err := db.Query_one(buyerSB)
	if err != nil {
		return "", false
	}
	if buyer := string(buyerRes[0]); buyer != "" && !strings.EqualFold(buyer, claims.UserUID) {
		return "", false
	}

	// Etkinlik zaten acilmis mi (kayit linki, onceki yoklama ya da admin)? Silinmis olan da sayilir:
	// cop kutusundaki etkinligin yerine yenisi acilmaz.
	eventSB := sqlbuilder.NewSelectBuilder()
	eventSB.Select("uid", "(deleted_at IS NULL)::text",
		fmt.Sprintf("(%s = ANY(admins))::text", eventSB.Var(claims.UserUID))).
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

	eventUID, err = openPurchasedEvent(claims.UserUID, purchaseUID)
	if err != nil {
		fmt.Printf("[purchase] attach to signed-in buyer failed: purchase=%s user=%s err=%v\n", purchaseUID, claims.UserUID, err)
		return "", false
	}
	fmt.Printf("[purchase] attached to signed-in buyer: purchase=%s user=%s event=%s\n", purchaseUID, claims.UserUID, eventUID)
	return eventUID, true
}
