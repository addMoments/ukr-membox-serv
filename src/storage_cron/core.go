// Package storagecron handles event lifecycle automation:
//   - T-14 warning mails (host'a "14 gun icinde silinecek" uyarisi)
//   - T-0  soft-delete (storage_until gectiginde deleted_at doldurulur)
//   - export zip'lerini 3 gun sonra silme (saatlik, event_cleanup.ExportZipTTL)
//   - copteki foto/videolari 14 gun sonra kalici silme (saatlik, event_cleanup.TrashTTL)
//   - depolama / foto-video limiti %80 ve %100 mailleri (10 dakikada bir, limit_mail.go)
//
// Tasarim notlari:
//   - RunOnce idempotent: storage_warning_mail_sent_at ve deleted_at flag'leri
//     sayesinde tekrar koşturmak ek yan etki yaratmaz.
//   - dry_run: ilk prod tetiklerinde verilerin etkilenmemesi icin write/SMTP
//     calismayan inceleme modu. Sayilari rapor eder, calismayi simule eder.
//   - Periyodik tick (24 saatlik) Init icinde varsayilan olarak DEVRE DISI.
//     Manuel admin endpoint ile birkac kez koşturulup dogrulandiktan sonra
//     ilgili blok aciliarak gercek zamana alinir.
package storagecron

import (
	"fmt"
	eventcleanup "membox-serv/src/event_cleanup"
	"sync"
	"time"
)

// Result, tek bir RunOnce cikti raporu. Admin endpoint'inden JSON olarak doner.
type Result struct {
	DryRun           bool      `json:"dry_run"`
	WarningMailsSent int       `json:"warning_mails_sent"`
	WarningFailures  []string  `json:"warning_failures"` // event UID'leri
	SoftDeletedCount int       `json:"soft_deleted_count"`
	StartedAt        time.Time `json:"started_at"`
	FinishedAt       time.Time `json:"finished_at"`
}

// runMutex, ayni anda iki RunOnce calisirsa (admin double-click veya cron
// + manuel tetik cakismasi) seri hale getirir.
var runMutex sync.Mutex

// Init, main.go'dan cagirilir. Servis acilisinda bir kez RunOnce calistirir,
// ardindan 24 saatlik tick ile periyodik kosturma yapar.
// Manuel admin endpoint'i (RunStorageCheck) ayrica fail-safe olarak duruyor.
func Init() {
	fmt.Println("[storage_cron] initialised; tick=24h, boot run scheduled")

	go func() {
		if _, err := RunOnce(false); err != nil {
			fmt.Printf("[storage_cron] boot run error: %v\n", err)
		}
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			if _, err := RunOnce(false); err != nil {
				fmt.Printf("[storage_cron] tick run error: %v\n", err)
			}
		}
	}()

	// Export zip'leri ExportZipTTL (3 gun) dolunca silinir; saatlik bakilir ki ekranda yazan saatten
	// en fazla bir saat sonra gitsin.
	go func() {
		for {
			removed, err := eventcleanup.DeleteExpiredExportZips()
			if err != nil {
				fmt.Printf("[storage_cron] export zip cleanup error (%d removed): %v\n", removed, err)
			} else if removed > 0 {
				fmt.Printf("[storage_cron] removed %d export zip(s) older than %s\n", removed, eventcleanup.ExportZipTTL)
			}
			// Cop: ekranda "N days left" yaziyor; saatlik bakildigi icin en fazla bir saat gecikir.
			purged, err := eventcleanup.DeleteExpiredTrash()
			if err != nil {
				fmt.Printf("[storage_cron] trash cleanup error: %v\n", err)
			} else if purged > 0 {
				fmt.Printf("[storage_cron] deleted %d trashed upload(s) older than %s\n", purged, eventcleanup.TrashTTL)
			}
			time.Sleep(time.Hour)
		}
	}()

	// Limit mailleri (%80 / %100, sahibe): son yukleme alan etkinliklere LimitMailInterval'da bir bakilir.
	go func() {
		for {
			if n, err := RunLimitMails(false); err != nil {
				fmt.Printf("[limit_mail] run error: %v\n", err)
			} else if n > 0 {
				fmt.Printf("[limit_mail] %d limit mail(s) sent\n", n)
			}
			time.Sleep(LimitMailInterval)
		}
	}()

	// Demo etkinligi: misafir yuklemeleri bir saat sonra silinir; 5 dakikada bir bakilir, yani en gec 65 dakikada gider.
	go func() {
		for {
			removed, err := eventcleanup.DeleteExpiredDemoGuestUploads()
			if err != nil {
				fmt.Printf("[storage_cron] demo cleanup error (%d removed): %v\n", removed, err)
			} else if removed > 0 {
				fmt.Printf("[storage_cron] removed %d demo guest upload(s) older than %s\n", removed, eventcleanup.DemoGuestUploadTTL)
			}
			time.Sleep(5 * time.Minute)
		}
	}()
}

// RunOnce, uyari mail job'unu ve soft-delete job'unu sirayla calistirir.
// dryRun=true ise yazma/SMTP calismaz; sadece kac event etkilenecekti raporlar.
func RunOnce(dryRun bool) (Result, error) {
	runMutex.Lock()
	defer runMutex.Unlock()

	res := Result{DryRun: dryRun, StartedAt: time.Now()}

	mailSent, mailFails, err := sendWarningMails(dryRun)
	if err != nil {
		res.FinishedAt = time.Now()
		return res, fmt.Errorf("warning mails: %w", err)
	}
	res.WarningMailsSent = mailSent
	res.WarningFailures = mailFails

	deleted, err := softDeleteExpired(dryRun)
	if err != nil {
		res.FinishedAt = time.Now()
		return res, fmt.Errorf("soft delete: %w", err)
	}
	res.SoftDeletedCount = deleted

	res.FinishedAt = time.Now()
	fmt.Printf(
		"[storage_cron] run done dry=%v mails=%d failures=%d soft_deleted=%d duration=%s\n",
		dryRun, res.WarningMailsSent, len(res.WarningFailures), res.SoftDeletedCount,
		res.FinishedAt.Sub(res.StartedAt),
	)
	return res, nil
}

// Job implementasyonlari:
//   - sendWarningMails  -> warn_mail.go
//   - softDeleteExpired -> soft_delete.go
