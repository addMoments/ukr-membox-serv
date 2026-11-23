package routes

import (
	"encoding/json"
	"errors"
	"membox-serv/src/auth"
	db "membox-serv/src/db_layer"
	dbscripts "membox-serv/src/db_scripts"
	networkutils "membox-serv/src/network_utils"
	"membox-serv/src/utils"
	"net/http"
	"strconv"

	"github.com/gorilla/mux"
	"github.com/huandu/go-sqlbuilder"
)

type features_routes_typ struct{}

var FeaturesRoute features_routes_typ

// eventFeatures queries the union of all granted_features integers across the add-ons
// in the event's purchase cart, the event's current package (event_core_product_uid: the package
// the event was upgraded to, else the first order's package; a free event upgraded to Classic no
// longer keeps the free package's AddMoments ads feature 5)
// (event_core_product_uid) and add-ons bought later for the event (event-addons.go, 27-event-addons.sql;
// Has_feature ile ayni kural).
// eventAddonFeatures, etkinligin yalniz eklerden gelen ozellikleri: ilk siparisteki ekler ve sonradan
// alinan ek siparisleri (paket haric). Paket yukseltmesiyle birlikte satilacak ekler hesaplanirken
// gecerli paketin yerine hedef paket konur (event-addons.go packageUpgradeAddonOptions).
func eventAddonFeatures(eventUID string) (featureIDs []int, err error) {
	bldr := sqlbuilder.BuildNamed(`
		SELECT DISTINCT unnest(p.granted_features)::text
		FROM events e
		INNER JOIN purchases pu ON pu.uid = e.purchase_uid
		                        OR (pu.event_uid = e.uid AND pu.upgrade_applied_at IS NOT NULL)
		INNER JOIN cart_items ci ON ci.cart_uid = pu.cart_uid
		INNER JOIN products p ON p.uid = ci.product_uid AND p.is_add_on
		WHERE e.uid = ${event_uid}
		  AND e.deleted_at IS NULL
	`, map[string]interface{}{"event_uid": eventUID})
	rows, err := db.Query_all(bldr)
	if err != nil {
		return
	}
	featureIDs = []int{}
	for _, row := range rows {
		if id, convErr := strconv.Atoi(string(row[0])); convErr == nil {
			featureIDs = append(featureIDs, id)
		}
	}
	return
}

func eventFeatures(eventUID string) (featureIDs []int, err error) {
	bldr := sqlbuilder.BuildNamed(`
		SELECT DISTINCT unnest(p.granted_features) AS feature_id
		FROM events e
		INNER JOIN purchases pu ON e.purchase_uid = pu.uid
		INNER JOIN cart_items ci ON pu.cart_uid = ci.cart_uid
		INNER JOIN products p ON ci.product_uid = p.uid AND p.is_add_on
		WHERE e.uid = ${event_uid}
		  AND e.deleted_at IS NULL
		UNION
		SELECT unnest(p.granted_features)
		FROM events e
		INNER JOIN products p ON p.uid = event_core_product_uid(e.uid)
		WHERE e.uid = ${event_uid}
		  AND e.deleted_at IS NULL
		UNION
		SELECT unnest(p.granted_features)
		FROM events e
		INNER JOIN purchases pu ON pu.event_uid = e.uid AND pu.upgrade_applied_at IS NOT NULL
		INNER JOIN cart_items ci ON ci.cart_uid = pu.cart_uid
		INNER JOIN products p ON p.uid = ci.product_uid AND p.is_add_on
		WHERE e.uid = ${event_uid}
		  AND e.deleted_at IS NULL
	`, map[string]interface{}{
		"event_uid": eventUID,
	})

	rows, err := db.Query_all(bldr)
	if err != nil {
		return
	}

	featureIDs = []int{}
	for _, row := range rows {
		var id int
		var strVal = string(row[0])
		for _, b := range strVal {
			if b >= '0' && b <= '9' {
				id = id*10 + int(b-'0')
			}
		}
		featureIDs = append(featureIDs, id)
	}

	// Demo isareti bir urun hakki degil (site_settings demo_events); misafir sayfasi notu buna gore gosterir.
	demo, err := dbscripts.Is_demo_event(eventUID)
	if err != nil {
		return
	}
	if demo {
		featureIDs = append(featureIDs, dbscripts.FeatureDemo)
	}
	return
}

// Private returns the feature IDs for an event. Requires auth JWT and admin role.
// GET /api/event/:eventPackedUid/features
func (fr features_routes_typ) Private(w http.ResponseWriter, r *http.Request) {
	var stat_code = 0
	var err error

	defer func() {
		if err != nil {
			if errors.Is(err, dbscripts.ErrEventClosed) {
				_ = networkutils.SendErrorJSON(w, http.StatusGone, "EVENT_CLOSED", networkutils.EventClosedMessage(r))
				return
			}
			if stat_code == 0 {
				stat_code = 500
			}
			http.Error(w, err.Error(), stat_code)
		}
	}()

	claims, ok := r.Context().Value("claims").(auth.TokenClaims)
	if !ok {
		err = errors.New("unauthorized")
		stat_code = http.StatusUnauthorized
		return
	}

	eventPackedUID := mux.Vars(r)["eventPackedUid"]
	eventUID, err := utils.UUID.UnpackUUID(eventPackedUID)
	if err != nil {
		err = utils.Tag_err("feat1", err)
		return
	}

	is_admin, err := dbscripts.Is_events_admin(eventUID, claims.UserUID)
	if errors.Is(err, dbscripts.ErrEventClosed) {
		return
	}
	if err != nil {
		err = utils.Tag_err("feat2", err)
		return
	}
	if !is_admin {
		err = errors.New("unauthorized")
		stat_code = http.StatusForbidden
		return
	}

	featureIDs, err := eventFeatures(eventUID)
	if err != nil {
		err = utils.Tag_err("feat3", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(featureIDs)
}

// Public returns the feature IDs for an event. No auth required (used by guest pages).
// GET /api/event/:eventPackedUid/public-features
func (fr features_routes_typ) Public(w http.ResponseWriter, r *http.Request) {
	var stat_code = 0
	var err error

	defer func() {
		if err != nil {
			if stat_code == 0 {
				stat_code = 500
			}
			http.Error(w, err.Error(), stat_code)
		}
	}()

	eventPackedUID := mux.Vars(r)["eventPackedUid"]
	eventUID, err := utils.UUID.UnpackUUID(eventPackedUID)
	if err != nil {
		err = utils.Tag_err("pfeat1", err)
		return
	}

	featureIDs, err := eventFeatures(eventUID)
	if err != nil {
		err = utils.Tag_err("pfeat2", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(featureIDs)
}
