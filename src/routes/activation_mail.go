package routes

import (
	"fmt"
	"html"
	"io"
	db "membox-serv/src/db_layer"
	"membox-serv/src/env"
	"membox-serv/src/payments"
	sendemail "membox-serv/src/send_email"
	"membox-serv/src/utils"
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
	contentUK := []string{
		"Ваше замовлення підтверджено. Натисніть кнопку нижче, щоб створити акаунт і відкрити свою подію.",
		sendemail.Button(signupURL, "Створити акаунт"),
		sendemail.LinkHintUK(signupURL),
	}
	contentEN := []string{
		"Your order has been confirmed. Click the button below to set up your account and access your event.",
		sendemail.Button(signupURL, "Set Up My Account"),
		sendemail.LinkHintEN(signupURL),
	}
	noteUK, noteEN := purchaseMailNote(cartUID)
	if noteUK != "" {
		contentUK = append(contentUK, noteUK)
	}
	if noteEN != "" {
		contentEN = append(contentEN, noteEN)
	}
	return sendemail.Info_mail.SendAndKeepCopy([]string{email}, "Підтвердження оплати Add Moments / Add Moments Payment Confirmation", func(w io.WriteCloser) {
		sendemail.Write_html_uk_en(w, "Дякуємо за оплату!", contentUK, "Thank you for your payment!", contentEN)
	}, nil)
}

var mailNoteURL = regexp.MustCompile(`https?://[^\s<]+`)

// Ne: Sepetteki core paketin satin alma maili notunu iki dilde HTML olarak dondurur ("" = not yok).
// Nasil: products.options.purchase_mail_note (31, Ukraynaca) ve purchase_mail_note_en (37); metin kacirilir,
//
//	icindeki adresler tiklanir link olur, satir sonlari <br>.
//
// Neden: Fatih 2 Aralik: Canva tasarim linki Classic, Premium, 3 okul paketi ve Hero alicilarina
//
//	gitsin, Free ve Mini'ye gitmesin. Paket listesi kodda degil veride; hata maili engellemez.
func purchaseMailNote(cartUID string) (noteUK string, noteEN string) {
	if cartUID == "" {
		return "", ""
	}
	sb := sqlbuilder.NewSelectBuilder()
	sb.Select("COALESCE(p.options->>'purchase_mail_note', '')", "COALESCE(p.options->>'purchase_mail_note_en', '')").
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
		return "", ""
	}
	if len(rows) == 0 {
		return "", ""
	}
	return mailNoteHTML(string(rows[0][0])), mailNoteHTML(string(rows[0][1]))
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

// Ne: Paket yukseltmesi uygulandiktan sonra, hedef paketin satin alma notu varsa (Canva linki)
//
//	yukseltene bir onay maili gonderir.
//
// Nasil: Sepetteki package yukseltme kalemine bakar; hedef pakette purchase_mail_note var, cikis
//
//	paketinde yoksa (free -> Premium, Mini -> Classic/Premium) mail siparis e-postasina gider.
//	Arka planda calisir, hata yalniz loglanir.
//
// Neden: Fatih 2 Aralik 13:17: free'den Premium'a yukseltene de Canva linki gitsin. Yukseltmelere
//
//	aktivasyon maili gitmiyordu. Notu zaten almis paketten (Classic -> Premium) gecene tekrar gitmez.
func sendUpgradeMailAsync(purchaseUID string) {
	go func() {
		if err := sendUpgradeMail(purchaseUID); err != nil {
			fmt.Printf("[upgrade.mail] ERROR: purchase=%s err=%v\n", purchaseUID, err)
		}
	}()
}

func sendUpgradeMail(purchaseUID string) error {
	sb := sqlbuilder.NewSelectBuilder()
	sb.Select(
		"COALESCE(pu.purchase_info->>'email', '')",
		"COALESCE(pu.event_uid::text, '')",
		"COALESCE(t.display_name_en, t.id)",
		"t.options->>'purchase_mail_note'",
		"COALESCE(t.options->>'purchase_mail_note_en', '')",
	).
		From("purchases pu").
		Join("cart_items ci", "ci.cart_uid = pu.cart_uid").
		Join("products u", "u.uid = ci.product_uid").
		Join("products t", "t.id = u.options->>'upgrade_to'").
		JoinWithOption(sqlbuilder.LeftJoin, "products f", "f.id = u.options->>'upgrade_from'").
		Where(
			sb.Equal("pu.uid", purchaseUID),
			"u.options->>'upgrade_kind' = 'package'",
			"COALESCE(t.options->>'purchase_mail_note', '') <> ''",
			"COALESCE(f.options->>'purchase_mail_note', '') = ''",
		).
		Limit(1)
	rows, err := db.Query_all(sb)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	email, eventUID, packageName, note := string(rows[0][0]), string(rows[0][1]), string(rows[0][2]), mailNoteHTML(string(rows[0][3]))
	noteEN := mailNoteHTML(string(rows[0][4]))
	if email == "" || eventUID == "" || note == "" {
		return nil
	}
	packedEvent, err := utils.UUID.PackUUID(eventUID)
	if err != nil {
		return err
	}
	eventURL := "https://" + env.Env().ServRoot + "/event/" + packedEvent
	packageName = displayPackageName(packageName)

	fmt.Printf("[upgrade.mail] purchase=%s to=%s package=%s\n", purchaseUID, email, packageName)
	safeName := html.EscapeString(packageName)
	contentUK := []string{
		"Вашу подію переведено на пакет <b>" + safeName + "</b>. Натисніть кнопку нижче, щоб відкрити подію.",
		sendemail.Button(eventURL, "Відкрити подію"),
		note,
	}
	contentEN := []string{
		"Your event has been upgraded to <b>" + safeName + "</b>. Click the button below to open your event.",
		sendemail.Button(eventURL, "Open My Event"),
	}
	if noteEN != "" {
		contentEN = append(contentEN, noteEN)
	}
	return sendemail.Info_mail.SendAndKeepCopy([]string{email}, "Підтвердження покращення пакета Add Moments / Add Moments Upgrade Confirmation", func(w io.WriteCloser) {
		sendemail.Write_html_uk_en(w, "Дякуємо за покращення пакета!", contentUK, "Thank you for your upgrade!", contentEN)
	}, nil)
}

// "PREMIUM" -> "Premium", "SCHOOL MINI" -> "School Mini" (urun adlari panelde buyuk harfle duruyor).
func displayPackageName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || strings.ToUpper(name) != name {
		return name
	}
	words := strings.Fields(strings.ToLower(name))
	for i, w := range words {
		r := []rune(w)
		words[i] = strings.ToUpper(string(r[0])) + string(r[1:])
	}
	return strings.Join(words, " ")
}
