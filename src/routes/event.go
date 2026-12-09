package routes

import (
	"errors"
	"log"
	"membox-serv/src/auth"
	db "membox-serv/src/db_layer"
	dbscripts "membox-serv/src/db_scripts"
	eventcleanup "membox-serv/src/event_cleanup"
	networkutils "membox-serv/src/network_utils"
	"membox-serv/src/utils"
	"net/http"

	"github.com/gorilla/mux"
	"github.com/huandu/go-sqlbuilder"
)

type event_routes_typ struct{}

var EventRoutes event_routes_typ

// Stats, event icin frontend'in kullanacagi contributor ve limit metriklerini dondurur.
func (er event_routes_typ) Stats(w http.ResponseWriter, r *http.Request) {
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
	if !ok {
		err = errors.New("unauthorized")
		stat_code = http.StatusUnauthorized
		return
	}

	eventPackedUID := mux.Vars(r)["eventPackedUid"]
	eventUID, err := utils.UUID.UnpackUUID(eventPackedUID)
	if err != nil {
		err = utils.Tag_err("evs1", err)
		return
	}

	isAdmin := false
	isAdmin, err = dbscripts.Is_events_admin(eventUID, claims.UserUID)
	if errors.Is(err, dbscripts.ErrEventClosed) {
		return
	}
	if err != nil {
		err = utils.Tag_err("evs2", err)
		return
	}
	if !isAdmin {
		err = errors.New("unauthorized")
		stat_code = http.StatusForbidden
		return
	}

	guestLimit := 0
	guestLimit, err = dbscripts.Event_limit(eventUID, "guest_count")
	if err != nil {
		err = utils.Tag_err("evs3", err)
		return
	}

	contributorCount := 0
	contributorCount, err = dbscripts.Event_contributor_count(eventUID)
	if err != nil {
		err = utils.Tag_err("evs4", err)
		return
	}

	guestCount := 0
	guestCount, err = dbscripts.Event_guest_count(eventUID)
	if err != nil {
		err = utils.Tag_err("evs5", err)
		return
	}

	// Medya ve depolama kullanimi + limitleri (Excel madde 2.17). Tanimsiz limit -1 doner
	// ve frontend bunu "sinirsiz" olarak gosterir.
	mediaCount := 0
	mediaCount, err = dbscripts.Event_media_count(eventUID)
	if err != nil {
		err = utils.Tag_err("evs6", err)
		return
	}

	mediaLimit := -1
	if v, defined, limErr := dbscripts.Event_option_number(eventUID, "media_count"); limErr == nil && defined {
		mediaLimit = int(v)
	}

	storageBytes := int64(0)
	storageBytes, err = dbscripts.Event_storage_bytes(eventUID)
	if err != nil {
		err = utils.Tag_err("evs7", err)
		return
	}

	optionOrUnlimited := func(key string) float64 {
		if v, defined, limErr := dbscripts.Event_option_number(eventUID, key); limErr == nil && defined {
			return v
		}
		return -1
	}

	payload = map[string]interface{}{
		"contributor_count":      contributorCount,
		"guest_count":            guestCount,
		"guest_limit":            guestLimit,
		"media_count":            mediaCount,
		"media_limit":            mediaLimit,
		"storage_bytes":          storageBytes,
		"storage_limit_gb":       optionOrUnlimited("storage_gb"),
		"guest_media_limit":      optionOrUnlimited("guest_media_count"),
		"guest_storage_limit_gb": optionOrUnlimited("guest_storage_gb"),
	}
	log.Printf(
		"[event.stats] event_packed_uid=%s event_uid=%s contributor_count=%d guest_count=%d guest_limit=%d",
		eventPackedUID,
		eventUID,
		contributorCount,
		guestCount,
		guestLimit,
	)
	stat_code = http.StatusOK
}

func (er event_routes_typ) Delete(w http.ResponseWriter, r *http.Request) {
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

	eventPackedUID := mux.Vars(r)["eventPackedUid"]
	eventUID, err := utils.UUID.UnpackUUID(eventPackedUID)
	if err != nil {
		err = utils.Tag_err("evd1", err)
		return
	}

	activeAdminBldr := sqlbuilder.BuildNamed(`
		SELECT COUNT(*)
		FROM events
		WHERE uid = ${event_uid}
			AND ${user_uid}::uuid = ANY(admins)
			AND deleted_at IS NULL
	`, map[string]interface{}{
		"event_uid": eventUID,
		"user_uid":  claims.UserUID,
	})

	res, queryErr := db.Query_one(activeAdminBldr)
	if queryErr != nil {
		err = utils.Tag_err("evd2", queryErr)
		return
	}

	if string(res[0]) == "1" {
		// Manual delete artik ayni response sozlesmesini koruyarak upload
		// snapshot'i alir, medya satirlarini DB'den ve dosyalari S3'ten temizler.
		_, err = eventcleanup.PurgeUploadsAndSoftDeleteEvent(
			eventUID,
			claims.UserUID,
			eventcleanup.SnapshotReasonManualDelete,
		)
		if err != nil {
			err = utils.Tag_err("evd2.1", err)
			return
		}
		payload = map[string]interface{}{
			"success":        true,
			"already_closed": false,
		}
		stat_code = http.StatusOK
		return
	}
	alreadyClosedBldr := sqlbuilder.BuildNamed(`
		SELECT COUNT(*)
		FROM events
		WHERE uid = ${event_uid}
			AND ${user_uid}::uuid = ANY(admins)
			AND deleted_at IS NOT NULL
	`, map[string]interface{}{
		"event_uid": eventUID,
		"user_uid":  claims.UserUID,
	})

	res, queryErr = db.Query_one(alreadyClosedBldr)
	if queryErr != nil {
		err = utils.Tag_err("evd3", queryErr)
		return
	}

	if string(res[0]) == "1" {
		payload = map[string]interface{}{
			"success":        true,
			"already_closed": true,
		}
		stat_code = http.StatusOK
		return
	}

	err = errors.New("unauthorized")
	stat_code = http.StatusForbidden
}

// Ucretsiz tek seferlik "1 ay uzat" (POST /event/{id}/extend-storage) Fatih 8 Aralik 2026 ile kalkti ("we should
// not have this in general"; Mini'de bedava +1 ay aliniyordu). Sure yalniz ucretli yukseltmeyle uzar (upgrade.go).
