package routes

import (
	"fmt"
	"html"
	"io"
	db "membox-serv/src/db_layer"
	"membox-serv/src/env"
	"membox-serv/src/payments"
	sendemail "membox-serv/src/send_email"
	"regexp"
	"strings"

	"github.com/huandu/go-sqlbuilder"
)

// Ne: Bir satin alma icin signup (aktivasyon) linkini uretir.
// Nasil: payments.PaymentToken'i sifreleyip /signup/<token> adresini kurar.
// Neden: Ayni link hem odeme callback'inde, hem odeme durumu ucunda, hem de admin
//
//	panelindeki "yeniden gonder" isinde lazim; tek yerden uretilsin.
func activationSignupURL(packedPurchaseUID, email string) (string, error) {
	pt := payments.PaymentToken{
		ReferenceNo: packedPurchaseUID,
		Status:      "m:" + email,
		Provider:    "admt_payment",
	}

	tkn, err := pt.Encrypt(env.Env().PaymentSecret)
	if err != nil {
		return "", err
	}

	return "https://" + env.Env().ServRoot + "/signup/" + tkn, nil
}

// Ne: Satin alma sonrasi gonderilen aktivasyon mailini yollar.
// Nasil: Odeme callback'i ve admin panelindeki yeniden gonderme ayni fonksiyonu cagirir. cartUID
//
//	verilirse sepetteki core paketin options.purchase_mail_note metni butonun altina eklenir.
//
// Neden: Metin iki yerde ayri ayri dursa zamanla birbirinden ayrilir; musteriye giden
//
//	mailin ikinci gonderimde farkli gorunmesi istenmez.
func sendActivationMail(email, signupURL, cartUID string) error {
	content := []string{
		"Your order has been confirmed. Click the button below to set up your account and access your event.",
		sendemail.Button(signupURL, "Set Up My Account"),
		"If the button doesn't work, copy and paste this link into your browser:<br>" + signupURL,
	}
	if note := purchaseMailNote(cartUID); note != "" {
		content = append(content, note)
	}
	return sendemail.Info_mail.SendAndKeepCopy([]string{email}, "Add Moments Payment Confirmation", func(w io.WriteCloser) {
		sendemail.Write_html(w, "Thank you for your payment!", content)
	}, nil)
}

var mailNoteURL = regexp.MustCompile(`https?://[^\s<]+`)

// Ne: Sepetteki core paketin satin alma maili notunu HTML olarak dondurur ("" = not yok).
// Nasil: products.options.purchase_mail_note (31-purchase-mail-note.sql); metin kacirilir,
//
//	icindeki adresler tiklanir link olur, satir sonlari <br>.
//
// Neden: Fatih 2 Aralik: Canva tasarim linki Classic, Premium, 3 okul paketi ve Hero alicilarina
//
//	gitsin, Free ve Mini'ye gitmesin. Paket listesi kodda degil veride; hata maili engellemez.
func purchaseMailNote(cartUID string) string {
	if cartUID == "" {
		return ""
	}
	sb := sqlbuilder.NewSelectBuilder()
	sb.Select("COALESCE(p.options->>'purchase_mail_note', '')").
		From("cart_items ci").
		Join("products p", "p.uid = ci.product_uid").
		Where(
			sb.Equal("ci.cart_uid", cartUID),
			"p.is_add_on = FALSE",
			"(p.options->>'corePackage')::BOOLEAN IS TRUE",
		).
		OrderBy("ci.uid").Limit(1)
	rows, err := db.Query_all(sb)
	if err != nil {
		fmt.Println("[activation.mail] note lookup error (non-fatal):", err)
		return ""
	}
	if len(rows) == 0 {
		return ""
	}
	return mailNoteHTML(string(rows[0][0]))
}

func mailNoteHTML(note string) string {
	note = strings.TrimSpace(note)
	if note == "" {
		return ""
	}
	escaped := html.EscapeString(note)
	linked := mailNoteURL.ReplaceAllStringFunc(escaped, func(u string) string {
		return sendemail.A(u, u)
	})
	return strings.ReplaceAll(linked, "\n", "<br>")
}
