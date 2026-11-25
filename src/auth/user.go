package auth

import (
	"context"
	"errors"
	"fmt"
	"log"
	db "membox-serv/src/db_layer"
	dbscripts "membox-serv/src/db_scripts"
	"membox-serv/src/env"
	networkutils "membox-serv/src/network_utils"
	"membox-serv/src/utils"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/huandu/go-sqlbuilder"
)

var ErrPackageLimitExceeded = errors.New("package limit exceeded")

const PackageLimitExceededCode = "PACKAGE_LIMIT_EXCEEDED"
const PackageLimitExceededMessage = "You have exceeded your package limit. Please contact help center."

func logGuestMetrics(eventUID string, source string) {
	guestLimit, err := dbscripts.Event_limit(eventUID, "guest_count")
	if err != nil {
		fmt.Printf("[guest-metrics] source=%s event_uid=%s err=limit_fetch_failed detail=%v\n", source, eventUID, err)
		return
	}

	guestCount, err := dbscripts.Event_guest_count(eventUID)
	if err != nil {
		fmt.Printf("[guest-metrics] source=%s event_uid=%s err=guest_count_failed detail=%v\n", source, eventUID, err)
		return
	}

	contributorCount, err := dbscripts.Event_contributor_count(eventUID)
	if err != nil {
		fmt.Printf("[guest-metrics] source=%s event_uid=%s err=contributor_count_failed detail=%v\n", source, eventUID, err)
		return
	}

	fmt.Printf(
		"[guest-metrics] source=%s event_uid=%s guest_count=%d contributor_count=%d guest_limit=%d\n",
		source,
		eventUID,
		guestCount,
		contributorCount,
		guestLimit,
	)
}

// participantNamespace, giris yapmis kullanicilar icin event bazli participant UID
// uretiminde kullanilan sabit UUIDv5 namespace'idir.
// DEGISTIRILMEMELI: degisirse mevcut kullanicilar yeni participant kimligi alir ve
// eski paylasimlariyla baglari kopar.
var participantNamespace = uuid.Must(uuid.Parse("b7c9e4f2-3a1d-4e88-9c05-6d2f8a3b5e71"))

// DerivedParticipantUID, (userUID, eventUID) ciftinin deterministik participant UID'idir.
// Kalici silme de bunu kullanir: baska event'e dusmus paylasimlar, sahibi o event'e
// girdiginde resolveAuthParticipantUID'in bulacagi kayda tasinir.
func DerivedParticipantUID(userUID string, eventUID string) string {
	return uuid.NewSHA1(participantNamespace, []byte(userUID+":"+eventUID)).String()
}

// EventAdminParticipantUIDs, etkinligin sahip ve ortak yoneticilerinin bu etkinlikte yukleme yaparken
// kullanabilecegi butun participant uid'lerini doner: hesap uid'i (legacy kayit) ve turev uid.
// Demo etkinliginde "bizim" yuklemelerimizi misafirlerinkinden ayirmak icin kullanilir.
func EventAdminParticipantUIDs(eventUID string) ([]string, error) {
	admins, err := dbscripts.Event_admins(eventUID)
	if err != nil {
		return nil, err
	}
	uids := make([]string, 0, len(admins)*2)
	for _, admin := range admins {
		uids = append(uids, admin, DerivedParticipantUID(admin, eventUID))
	}
	return uids, nil
}

// resolveAuthParticipantUID, giris yapmis kullanicinin bu event'e ozel participant kaydini
// bulur, yoksa olusturur.
// Nasil: (userUID, eventUID) ciftinden deterministik bir UUIDv5 turetir. Bu event'te legacy
// (uid = userUID) ya da turev kayit varsa onu kullanir, ikisi de yoksa turev UID ile ekler.
// Neden: participants.uid primary key oldugu icin kullanicinin hesap UID'i yalnizca tek bir
// event'e baglanabiliyordu; ikinci event'in misafir sayfasinda kayit hic olusmuyor,
// host galeride ismi goremiyor ve misafir sayimi eksik kaliyordu.
func resolveAuthParticipantUID(userUID string, eventUID string) (participantUID string, err error) {
	derivedUID := DerivedParticipantUID(userUID, eventUID)

	// Legacy ve turev kayit ayni sorguda aranir; legacy oncelikli secilir ki bugune kadar
	// userUID ile yazilmis kayitlar ve onlara bagli paylasimlar oldugu gibi korunsun.
	sb := sqlbuilder.BuildNamed(`
		SELECT uid
		FROM participants
		WHERE event_uid = ${event_uid}
		  AND uid IN (${user_uid}, ${derived_uid})
		ORDER BY (uid = ${user_uid}) DESC
		LIMIT 1
	`, map[string]interface{}{
		"event_uid":   eventUID,
		"user_uid":    userUID,
		"derived_uid": derivedUID,
	})

	// Query_one satir bulamazsa hata dondurur; kayit olmamasi burada normal bir durum
	// oldugu icin Query_all kullanilir.
	rows, err := db.Query_all(sb)
	if err != nil {
		return "", utils.Tag_err("rap1", err)
	}
	if len(rows) > 0 && len(rows[0]) > 0 {
		return string(rows[0][0]), nil
	}

	packedDerivedUID, err := utils.UUID.PackUUID(derivedUID)
	if err != nil {
		return "", utils.Tag_err("rap2", err)
	}

	ib := sqlbuilder.NewInsertBuilder()
	ib.InsertInto("participants")
	ib.Cols("uid", "name", "event_uid")
	// "guest-" oneki anonim misafir akisiyla ayni format; frontend bu onekle baslayan
	// otomatik isimleri kullaniciya gostermiyor.
	ib.Values(derivedUID, "guest-"+packedDerivedUID, eventUID)
	// Kolon belirtilmeyen bicim hem primary key hem UNIQUE(name, event_uid) cakismasini
	// yutar; eszamanli iki istek yarissa bile hata uretmez.
	ib.SQL("ON CONFLICT DO NOTHING")
	err = db.Exec(ib)
	if err != nil {
		return "", utils.Tag_err("rap3", err)
	}

	return derivedUID, nil
}

func EmailExists(email string) (exists bool, err error) {
	sb := sqlbuilder.NewSelectBuilder()
	sb.Select("COUNT(*)").From("users").Where(sb.Equal("mail", email))
	res, err := db.Query_one(sb)
	if err != nil {
		return
	}
	exists = string(res[0]) != "0"
	return
}

// AuthMiddleware is a unified middleware for both users and guests.
// IP validation is role-based (only enforced for "auth" role in ValidateToken).
func AuthMiddleware(next http.HandlerFunc, role string) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		var stat_code int
		var claims TokenClaims
		var redr_url string

		defer (func() {
			// Ne: Reddedilen her istek tek satir halinde loglanir.
			// Nasil: sebep + istenen rol + method + path + X-Event + client IP yazilir;
			//        token ve claim icerigi ASLA loglanmaz.
			// Neden: Asagidaki dallarin hepsi yaniti istemciye yollayip sunucuda hicbir iz
			//        birakmiyordu. "QR okutunca 404" sikayeti bu yuzden loglardan teshis
			//        edilemedi; local-proxy'de ayni bosluk 6976cf3 ile kapatilmisti.
			logDenied := func(reason string) {
				log.Printf("AuthMiddleware DENY: reason=%s want_role=%s method=%s path=%s event=%s ip=%s",
					reason, role, r.Method, r.URL.Path, r.Header.Get("X-Event"), GetClientIP(r))
			}

			if redr_url != "" {
				logDenied("redirect:" + redr_url)
				http.Redirect(w, r, redr_url, http.StatusTemporaryRedirect)
				return
			}
			if err != nil {
				logDenied(err.Error())
				if errors.Is(err, ErrPackageLimitExceeded) {
					_ = networkutils.SendErrorJSON(
						w,
						http.StatusForbidden,
						PackageLimitExceededCode,
						PackageLimitExceededMessage,
					)
					return
				}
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

			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), "claims", claims)))
		})()

		ip := GetClientIP(r)

		// Extract token using the centralized getter
		encToken, tokenErr := GetToken(r)
		if tokenErr != nil {
			if role == "webanon" {
				eventPackedUID := r.Header.Get("X-Event")
				eventUID := ""
				eventUID, err = utils.UUID.UnpackUUID(eventPackedUID)
				if err != nil {
					err = utils.Tag_err("gu3", err)
					return
				}
				logGuestMetrics(eventUID, "webanon.no-token")
				isClosed := false
				isClosed, err = dbscripts.Is_event_closed(eventUID)
				if err != nil {
					err = utils.Tag_err("gu3.1", err)
					return
				}
				if isClosed {
					err = dbscripts.ErrEventClosed
					return
				}

				is_live := false
				is_live, err = dbscripts.Is_event_live(eventUID)
				if err != nil {
					err = utils.Tag_err("gu4", err)
					return
				}

				if !is_live {
					err = errors.New("event is not live")
					return
				}
				// Demo etkinliginin sahibi giris yapmissa yeni anonim misafir yerine kendi
				// participant'iyla girer; yuklemeleri silinmez (demo_owner.go).
				if ownerParticipant := demoOwnerParticipant(r, eventUID); ownerParticipant != "" {
					claims, err = issueDemoOwnerGuestToken(w, TokenClaims{}, ownerParticipant, eventUID)
					if err != nil {
						err = utils.Tag_err("gu4.2", err)
					}
					return
				}
				claims, _, err = Authorize(w, r, role, "", eventPackedUID)
				return
			}

			redr_url = "/signin"
			err = tokenErr
			stat_code = http.StatusUnauthorized
			return
		}

		claims, err = ValidateToken(encToken, ip)
		if err != nil {
			stat_code = 401
			return
		}

		if role == "webanon" && claims.Role == "webanon" {
			eventPackedUID := r.Header.Get("X-Event")
			eventUID := ""
			eventUID, err = utils.UUID.UnpackUUID(eventPackedUID)
			if err != nil {
				err = utils.Tag_err("gu3", err)
				return
			}
			logGuestMetrics(eventUID, "webanon.with-token")
			is_live := false
			is_live, err = dbscripts.Is_event_live(eventUID)
			if err != nil {
				err = utils.Tag_err("gu4", err)
				return
			}
			if !is_live {
				err = errors.New("event is not live")
				return
			}

			// Ne: Token'daki participant bu event'e ait degilse 401 doner.
			// Nasil: core.ts 401'de saklanan token'i silip istegi tokensiz tekrarlar; serv o
			//        event icin yeni participant ve token uretir.
			// Neden: Baska event'in token'i kabul edildiginde paylasimlar o event'in
			//        participant'ina yaziliyordu (client_uid bir event'te, event_uid baskasinda);
			//        asagidaki "ev" yenilemesi de bu yanlis eslesmeyi kalici hale getiriyordu.
			inEvent := false
			inEvent, err = dbscripts.Participant_in_event(claims.UserUID, eventUID)
			if err != nil {
				err = utils.Tag_err("gu4.05", err)
				return
			}
			if !inEvent {
				err = errors.New("guest token belongs to another event")
				stat_code = http.StatusUnauthorized
				return
			}

			// Demo sahibi daha once (giris yapmadan ya da bu duzeltmeden once) anonim misafir
			// token'i almis olabilir; o token sahibin participant'iyla degistirilir.
			if ownerParticipant := demoOwnerParticipant(r, eventUID); ownerParticipant != "" && ownerParticipant != claims.UserUID {
				claims, err = issueDemoOwnerGuestToken(w, claims, ownerParticipant, eventUID)
				if err != nil {
					err = utils.Tag_err("gu4.3", err)
				}
				return
			}

			// Ne: Albumlerden onceki misafir token'larinda "ev" claim'i yok; PostgREST
			//     RLS'i bu claim'e bakarak album gosterdigi icin token yenilenir.
			// Nasil: Ayni participant UID ile yeni token basilir, X-Auth-Token ile doner;
			//        frontend mevcut mekanizmayla saklar. Sadece bir kez olur.
			// Neden: Aksi halde eski token'li misafir hata almadan bos album listesi gorur
			//        ve core.ts'deki 401 yolu (token gecerli oldugu icin) devreye girmez.
			if claims.Ev == "" {
				claims, _, err = ReissueGuestToken(w, claims, eventUID, nil)
				if err != nil {
					err = utils.Tag_err("gu4.1", err)
					return
				}
			}
			return
		}

		if claims.Role != role {
			// Ne: Token rolu ile ucun bekledigi rol uyusmadiginda tek satir yazar.
			// Neden: Eskiden burada her istekte "auth auth" gibi baglamsiz bir satir
			//        cikiyordu; asil ilginc olan uyusmazlik ise hangi event'e ait oldugu
			//        belli olmadan geciyordu. Giris yapmis kullanicinin misafir sayfasina
			//        gelmesi tam olarak bu satirla tespit edildi.
			log.Printf("AuthMiddleware role mismatch: token_role=%s want_role=%s path=%s event=%s",
				claims.Role, role, r.URL.Path, r.Header.Get("X-Event"))

			if role == "webanon" && claims.Role == "auth" {
				eventPackedUID := r.Header.Get("X-Event")
				eventUID := ""
				eventUID, err = utils.UUID.UnpackUUID(eventPackedUID)
				if err != nil {
					err = utils.Tag_err("gu3", err)
					return
				}
				isClosed := false
				isClosed, err = dbscripts.Is_event_closed(eventUID)
				if err != nil {
					err = utils.Tag_err("gu3.1", err)
					return
				}
				if isClosed {
					err = dbscripts.ErrEventClosed
					return
				}

				/* is_admin, err := dbscripts.Is_events_admin(eventUID, claims.UserUID)
				if err != nil {
					err = utils.Tag_err("gu4", err)
					return
				}
				if !is_admin {
					err = errors.New("unauthorized")
					return
				} */

				// Ne: Giris yapmis kullaniciyi bu event'e ozel participant kaydina baglar ve
				//     istegin geri kalaninda hesap UID'i yerine o kaydin UID'ini kullandirir.
				// Nasil: resolveAuthParticipantUID kaydi bulur veya olusturur; claims o UID ile devam eder.
				//        /api/guest/whoami bunu "ui" olarak doner, /api/guest/upload ise client_uid olarak
				//        kullanir. Frontend participant UID'ini zaten whoami'den aldigi icin degisiklik gerekmez.
				// Neden: Hesap UID'i participants tablosunda primary key oldugundan kullanici yalnizca tek
				//        bir event'e baglanabiliyordu; ikinci event'te kayit hic olusmuyordu.
				var participantUID string
				participantUID, err = resolveAuthParticipantUID(claims.UserUID, eventUID)
				if err != nil {
					err = utils.Tag_err("gu5", err)
					return
				}

				claims.UserUID = participantUID
				claims.Ev = eventUID

				return
			}
			err = errors.New("unauthorized")
			stat_code = 401
			return
		}
	})
}

// Authorize creates a JWT token for the given role and user.
// - role: "auth" for authenticated users, "webanon" for anonymous guests
// - userUID: user identifier (if empty, a new UUID is generated for guests)
// Returns the JWT token that client should store and send via Authorization: Bearer header
func Authorize(w http.ResponseWriter, r *http.Request, role string, userUID string, eventPackedUID string) (claims TokenClaims, token string, err error) {
	// Generate userUID for guests if not provided
	if userUID == "" {
		if role == "auth" {
			err = errors.New("userUID is required for authenticated users")
			return
		}
		userUID = uuid.New().String()
	}

	// IP validation only applies to "auth" role
	ip := "-"
	if role == "auth" {
		ip = GetClientIP(r)
	}

	now := time.Now()
	claims = TokenClaims{
		Role:    role,
		UserUID: userUID,
		IP:      ip,
		Exp:     now.Add(tokenLife).Unix(),
		Iat:     now.Unix(),
	}

	// Misafir token'i etkinligini tasir; RLS album gorunurlugunu buradan okur.
	if role == "webanon" && eventPackedUID != "" {
		var evUID string
		evUID, err = utils.UUID.UnpackUUID(eventPackedUID)
		if err != nil {
			err = utils.Tag_err("au0", err)
			return
		}
		claims.Ev = evUID
	}

	fmt.Println("authorize", role, claims)

	token, err = claims.GenerateToken(env.Env().Jwt_secret)
	if err != nil {
		return
	}

	// Set token using the centralized setter
	SetToken(w, token)

	if role == "webanon" {
		var eventUID string
		var shortuuid string
		eventUID, err = utils.UUID.UnpackUUID(eventPackedUID)
		if err != nil {
			err = utils.Tag_err("au1", err)
			return
		}

		// Yeni guest event sayfasina girerken limiti contributor sayisina gore kontrol et.
		err = dbscripts.Check_contributor_limit_for_new_guest(eventUID)
		if err != nil {
			if errors.Is(err, dbscripts.ErrGuestLimitReached) || errors.Is(err, dbscripts.ErrLimitReached) {
				err = ErrPackageLimitExceeded
				return
			}
			err = utils.Tag_err("au1.0", err)
			return
		}

		newUUID := uuid.New().String()
		shortuuid, err = utils.UUID.PackUUID(newUUID)
		if err != nil {
			err = utils.Tag_err("au1.1", err)
			return
		}

		ib := sqlbuilder.NewInsertBuilder()
		ib.InsertInto("participants")
		ib.Cols("uid", "name", "event_uid")
		ib.Values(userUID, "guest-"+shortuuid, eventUID)
		err = db.Exec(ib)
		if err != nil {
			return
		}

	}

	r = r.WithContext(context.WithValue(r.Context(), "claims", claims))
	return
}

// ReissueGuestToken, mevcut misafir icin ayni participant UID ile yeni bir token basar.
// Nasil: ev claim'i eventUID olur, al listesine extraAlbums eklenir (tekrarsiz),
//
//	X-Auth-Token basligiyla doner ve claims guncellenmis haliyle geri verilir.
//
// Neden: Iki yerde gerekiyor: (1) eski token'a "ev" eklemek, (2) private/protected
//
//	album acildiginda "al" listesini buyutmek. Participant satiri yaratilmaz.
func ReissueGuestToken(w http.ResponseWriter, current TokenClaims, eventUID string, extraAlbums []string) (claims TokenClaims, token string, err error) {
	if current.Role != "webanon" {
		err = errors.New("only guest tokens can be reissued")
		return
	}

	albums := make([]string, 0, len(current.Al)+len(extraAlbums))
	seen := map[string]bool{}
	for _, a := range append(append([]string{}, current.Al...), extraAlbums...) {
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		albums = append(albums, a)
	}

	now := time.Now()
	claims = TokenClaims{
		Role:    "webanon",
		UserUID: current.UserUID,
		IP:      "-",
		Exp:     now.Add(tokenLife).Unix(),
		Iat:     now.Unix(),
		Ev:      eventUID,
		Al:      albums,
	}

	token, err = claims.GenerateToken(env.Env().Jwt_secret)
	if err != nil {
		return
	}

	SetToken(w, token)
	return
}
