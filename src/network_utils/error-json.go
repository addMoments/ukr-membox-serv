package networkutils

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func SendErrorJSON(w http.ResponseWriter, status int, code string, message string) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(APIError{
		Code:    code,
		Message: message,
	})
}

func RequestLang(r *http.Request) string {
	acceptLanguage := r.Header.Get("Accept-Language")
	if acceptLanguage == "" {
		return "en"
	}

	base := strings.Split(strings.Split(acceptLanguage, ",")[0], "-")[0]
	base = strings.ToLower(strings.TrimSpace(base))
	if base == "uk" || base == "ua" {
		return "uk"
	}

	return "en"
}

func EventClosedMessage(r *http.Request) string {
	if RequestLang(r) == "uk" {
		return "Цю подію закрито."
	}
	return "This event is closed."
}

// CollaboratorLimitMessage: paketin collaborator siniri dolu (Fatih 1 Aralik 2026). Davet eden host da davet
// edilen kisi de gorur; frontend COLLABORATOR_LIMIT_REACHED kodunu kendi metniyle de gosterebilir.
func CollaboratorLimitMessage(r *http.Request, limit int) string {
	if RequestLang(r) == "uk" {
		if limit <= 0 {
			return "Пакет цієї події не включає співорганізаторів. Щоб додати їх, покращіть пакет."
		}
		return fmt.Sprintf("Пакет цієї події включає до %d співорганізаторів. Щоб додати більше, покращіть пакет.", limit)
	}
	if limit <= 0 {
		return "The package of this event does not include collaborators. Upgrade the package to add them."
	}
	return fmt.Sprintf("The package of this event includes up to %d collaborators. Upgrade the package to add more.", limit)
}
