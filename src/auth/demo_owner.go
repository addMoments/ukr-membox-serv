package auth

import (
	"fmt"
	dbscripts "membox-serv/src/db_scripts"
	"net/http"
	"strings"
)

// AccountTokenHeader, misafir sayfasinin serv isteklerine ekledigi hesap token'i basligi.
// Frontend (core.ts) yalnizca /guest/... altinda ve tarayicida hesap girisi varsa gonderir.
const AccountTokenHeader = "X-Account-Token"

// demoOwnerParticipant, demo etkinliginin misafir sayfasindaki istek etkinligin sahibinden ya da
// ortak yoneticisinden geliyorsa, o hesabin bu etkinlikteki participant uid'ini doner (yoksa olusturur);
// aksi halde "" doner.
//
// Neden (Fatih 25 Kasim): demo temizligi sahibin yuklemelerini hesap uid'inden ve turev participant
// uid'inden tanir (EventAdminParticipantUIDs). Ama misafir sayfasi 2 Eylul'den beri giris yapmis
// kisiye de her zaman yeni anonim participant veriyor (core.ts updateCurrKey), yani partnership@
// ile giris yapip demo linkinden yuklenenler ziyaretci sayiliyor, 30 dosya sinirina giriyor ve bir saat
// sonra siliniyordu.
//
// Nasil: hesap token'i ayri baslikta gelir; Authorization misafir token'i olarak kalir, PostgREST'e
// giden istekler degismez. Yalniz demo etkinliklerinde uygulanir; diger etkinliklerde giris yapmis
// misafir eskisi gibi anonimdir. Gecersiz/suresi dolmus hesap token'i ya da okuma hatasi sessizce eski
// davranisa duser: misafir sayfasi bu yuzden hic kirilmamali.
func demoOwnerParticipant(r *http.Request, eventUID string) string {
	accountToken := strings.TrimSpace(r.Header.Get(AccountTokenHeader))
	if accountToken == "" || eventUID == "" {
		return ""
	}
	account, err := ValidateToken(accountToken, GetClientIP(r))
	if err != nil || account.Role != "auth" || account.UserUID == "" {
		return ""
	}

	demo, err := dbscripts.Is_demo_event(eventUID)
	if err != nil {
		fmt.Printf("[demo] owner check: event=%s demo flag read failed: %v\n", eventUID, err)
		return ""
	}
	if !demo {
		return ""
	}

	admins, err := dbscripts.Event_admins(eventUID)
	if err != nil {
		fmt.Printf("[demo] owner check: event=%s admins read failed: %v\n", eventUID, err)
		return ""
	}
	isAdmin := false
	for _, admin := range admins {
		if strings.EqualFold(admin, account.UserUID) {
			isAdmin = true
			break
		}
	}
	if !isAdmin {
		return ""
	}

	participantUID, err := resolveAuthParticipantUID(account.UserUID, eventUID)
	if err != nil {
		fmt.Printf("[demo] owner check: event=%s user=%s participant failed: %v\n", eventUID, account.UserUID, err)
		return ""
	}
	return participantUID
}

// issueDemoOwnerGuestToken, demo sahibinin participant uid'i ile misafir token'i basar (X-Auth-Token).
// current, varsa eldeki misafir token'idir; actigi private/protected albumler korunur.
func issueDemoOwnerGuestToken(w http.ResponseWriter, current TokenClaims, participantUID string, eventUID string) (TokenClaims, error) {
	base := TokenClaims{Role: "webanon", UserUID: participantUID}
	if current.Role == "webanon" && strings.EqualFold(current.Ev, eventUID) {
		base.Al = current.Al
	}
	claims, _, err := ReissueGuestToken(w, base, eventUID, nil)
	if err != nil {
		return TokenClaims{}, err
	}
	fmt.Printf("[demo] owner guest token: event=%s participant=%s (was %s)\n", eventUID, participantUID, current.UserUID)
	return claims, nil
}

// IsDemoOwnerGuest, misafir token'inin demo etkinliginin sahibine/ortak yoneticisine ait olup olmadigini
// doner; /api/guest/whoami bunu demo_owner olarak verir, misafir sayfasi sahibe ayri not gosterir.
func IsDemoOwnerGuest(claims TokenClaims) bool {
	if claims.Role != "webanon" || claims.Ev == "" || claims.UserUID == "" {
		return false
	}
	demo, err := dbscripts.Is_demo_event(claims.Ev)
	if err != nil || !demo {
		return false
	}
	owners, err := EventAdminParticipantUIDs(claims.Ev)
	if err != nil {
		return false
	}
	for _, uid := range owners {
		if strings.EqualFold(uid, claims.UserUID) {
			return true
		}
	}
	return false
}
