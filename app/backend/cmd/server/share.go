package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	qrcode "github.com/skip2/go-qrcode"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type studyShareLinkSnapshot struct {
	ShareID              string
	PatientID            string
	StudyInstanceUID     string
	ViewerKind           string
	Channel              string
	Status               string
	MaxUses              int
	ConsumedUses         int
	ExpiresAt            time.Time
	RevokedAt            sql.NullTime
	RecipientLabel       string
	RecipientContact     string
	AllowDownload        bool
	CreatedByPhysicianID string
}

func normalizeStudyShareChannel(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "share":
		return "share"
	case "qr":
		return "qr"
	case "whatsapp":
		return "whatsapp"
	case "email":
		return "email"
	case "copy":
		return "copy"
	default:
		return ""
	}
}

func buildStudyShareQRCodeDataURL(shareURL string) (string, error) {
	png, err := qrcode.Encode(shareURL, qrcode.Medium, 320)
	if err != nil {
		return "", err
	}

	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png), nil
}

// createStudyShareLink persists a share link. patientID is set for patient links;
// createdByPhysicianID is set for physician links (which have no owner row) and
// identifies whose weekly download quota a recipient download is charged to.
// reqBody.AllowDownload decides whether the link also allows the ZIP download.
func (a *App) createStudyShareLink(ctx context.Context, patientID, studyUID, viewerKind, channel string, reqBody PatientStudyShareRequest, r *http.Request, maxExpiresAt time.Time, createdByPhysicianID string) (string, string, time.Time, int, error) {
	rawToken, err := randomToken(32)
	if err != nil {
		return "", "", time.Time{}, 0, err
	}

	duration := defaultStudyShareLinkDuration()
	if reqBody.ExpiresInHours > 0 {
		duration = time.Duration(reqBody.ExpiresInHours) * time.Hour
	}
	if duration > 7*24*time.Hour {
		duration = 7 * 24 * time.Hour
	}
	if duration < time.Hour {
		duration = time.Hour
	}
	expiresAt := time.Now().UTC().Add(duration)
	if !maxExpiresAt.IsZero() && maxExpiresAt.Before(expiresAt) {
		expiresAt = maxExpiresAt
	}
	if time.Now().UTC().After(expiresAt) {
		return "", "", time.Time{}, 0, errors.New("share link already expired")
	}

	maxUses := reqBody.MaxUses
	if maxUses <= 0 {
		maxUses = 10
	}
	if maxUses > 50 {
		maxUses = 50
	}

	_, err = a.db.ExecContext(ctx, `
		INSERT INTO study_share_links (
			token_hash, patient_id, study_instance_uid, viewer_kind, channel,
			status, max_uses, consumed_uses, expires_at, recipient_label, recipient_contact,
			allow_download, created_by_physician_id
		) VALUES (
			$1, CASE WHEN $2 = '' THEN NULL ELSE $2::uuid END, $3, $4, $5,
			'active', $6, 0, $7, NULLIF($8, ''), NULLIF($9, ''),
			$10, CASE WHEN $11 = '' THEN NULL ELSE $11::uuid END
		)
	`, tokenHash(rawToken), patientID, studyUID, viewerKind, channel, maxUses, expiresAt, strings.TrimSpace(reqBody.RecipientLabel), strings.TrimSpace(reqBody.RecipientContact), reqBody.AllowDownload, strings.TrimSpace(createdByPhysicianID))
	if err != nil {
		return "", "", time.Time{}, 0, err
	}

	shareURL := requestAbsoluteURL(r, "/share?t="+url.QueryEscape(rawToken))
	return shareURL, rawToken, expiresAt, maxUses, nil
}

func consumeAllowedSharedLink(link studyShareLinkSnapshot) bool {
	return (link.Status == "active" || link.Status == "consumed") && link.ConsumedUses > 0 && link.ConsumedUses <= link.MaxUses
}

func validateStudyShareLink(link studyShareLinkSnapshot, now time.Time) (viewerAccessGrantValidation, bool) {
	if link.RevokedAt.Valid {
		return viewerAccessGrantValidation{
			HTTPStatus: http.StatusForbidden,
			Message:    "share link revoked",
			Reason:     "revoked",
		}, true
	}
	if now.After(link.ExpiresAt) {
		return viewerAccessGrantValidation{
			HTTPStatus: http.StatusForbidden,
			Message:    "share link expired",
			Reason:     "expired",
		}, true
	}
	if link.ConsumedUses >= link.MaxUses {
		return viewerAccessGrantValidation{
			HTTPStatus: http.StatusForbidden,
			Message:    "share link already consumed",
			Reason:     "already_consumed",
		}, true
	}
	if link.Status != "active" {
		return viewerAccessGrantValidation{
			HTTPStatus: http.StatusForbidden,
			Message:    "share link inactive",
			Reason:     "inactive",
		}, true
	}
	return viewerAccessGrantValidation{}, false
}

func (a *App) consumeStudyShareLink(ctx context.Context, link studyShareLinkSnapshot) error {
	status := "active"
	if link.ConsumedUses+1 >= link.MaxUses {
		status = "consumed"
	}
	_, err := a.db.ExecContext(ctx, `
		UPDATE study_share_links
		SET consumed_uses = consumed_uses + 1,
		    first_opened_at = COALESCE(first_opened_at, now()),
		    last_opened_at = now(),
		    status = $2
		WHERE id = $1::uuid
	`, link.ShareID, status)
	return err
}

func (a *App) handleShareLanding(w http.ResponseWriter, r *http.Request) {
	a.serveShareLink(w, r, true)
}

// handleShareView consumes a use and redirects to the viewer. It is the target
// of the "Ver imágenes" action on the chooser page of downloadable links.
func (a *App) handleShareView(w http.ResponseWriter, r *http.Request) {
	a.serveShareLink(w, r, false)
}

// serveShareLink validates the link. With showChooser, downloadable links render
// the chooser page without consuming a use; otherwise the link is consumed and
// the recipient is redirected to the viewer (the pre-download behaviour).
func (a *App) serveShareLink(w http.ResponseWriter, r *http.Request, showChooser bool) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawToken := strings.TrimSpace(r.URL.Query().Get("t"))
	if rawToken == "" {
		http.Error(w, "missing share token", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	link, err := a.studyShareLinkByToken(ctx, rawToken)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<!doctype html><html><body><h1>Enlace inválido</h1><p>El enlace compartido no existe o ya no está disponible.</p></body></html>")
			return
		}
		http.Error(w, "failed to load share link", http.StatusInternalServerError)
		return
	}
	if validation, denied := validateStudyShareLink(link, time.Now().UTC()); denied {
		statusCode := validation.HTTPStatus
		if statusCode == 0 {
			statusCode = http.StatusForbidden
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(statusCode)
		_, _ = io.WriteString(w, "<!doctype html><html><body><h1>Enlace no disponible</h1><p>"+validation.Message+"</p></body></html>")
		return
	}

	if showChooser && link.AllowDownload {
		setActionDim(r.Context(), "study_uid", link.StudyInstanceUID)
		setActionDim(r.Context(), "channel", link.Channel)
		writeShareChooserPage(w, rawToken)
		return
	}

	if err := a.consumeStudyShareLink(ctx, link); err != nil {
		http.Error(w, "failed to consume share link", http.StatusInternalServerError)
		return
	}

	setActionDim(r.Context(), "study_uid", link.StudyInstanceUID)
	setActionDim(r.Context(), "viewer_kind", link.ViewerKind)
	setActionDim(r.Context(), "channel", link.Channel)
	setShareLinkCookie(w, r, append(shareLinkTokensFromRequest(r), rawToken), link.ExpiresAt)
	http.Redirect(w, r, studyShareTokenRedirectURL(rawToken, link), http.StatusFound)
}

// handleShareDownload streams the study ZIP to a recipient holding a downloadable
// share link. Downloading does not consume a view use. The professional weekly
// download quota is charged to the physician who created the link, at the same
// point and with the same limit as the portal download (enforcePhysicianDownloadLimit).
func (a *App) handleShareDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawToken := strings.TrimSpace(r.URL.Query().Get("t"))
	if rawToken == "" {
		http.Error(w, "missing share token", http.StatusBadRequest)
		return
	}

	lookupCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	link, ok := a.loadUsableShareLink(lookupCtx, w, rawToken)
	if !ok {
		return
	}
	if !link.AllowDownload {
		http.Error(w, "share link does not allow download", http.StatusForbidden)
		return
	}
	studyUID := link.StudyInstanceUID
	setActionDim(r.Context(), "study_uid", studyUID)
	setActionDim(r.Context(), "channel", link.Channel)

	quotaPhysicianID, quotaApplies, ok := shareDownloadQuotaOwner(link)
	if !ok {
		a.log("error", "share_download_creator_missing", map[string]any{
			"share_id":           link.ShareID,
			"study_instance_uid": studyUID,
		})
		http.Error(w, "share link download not available", http.StatusForbidden)
		return
	}

	isLocal, err := a.isStudyAvailableLocal(lookupCtx, studyUID)
	if err != nil {
		http.Error(w, "failed to validate share study", http.StatusInternalServerError)
		return
	}
	if !isLocal {
		http.Error(w, "study not available for share download", http.StatusNotFound)
		return
	}

	var quotaUsed, quotaLimit int
	if quotaApplies {
		used, limit, allowed, err := a.enforcePhysicianDownloadLimit(lookupCtx, quotaPhysicianID, studyUID)
		if err != nil {
			a.log("error", "share_download_limit_check_failed", map[string]any{
				"share_id":           link.ShareID,
				"physician_id":       quotaPhysicianID,
				"study_instance_uid": studyUID,
				"error":              err.Error(),
			})
			http.Error(w, "failed to validate physician download limit", http.StatusInternalServerError)
			return
		}
		if !allowed {
			a.log("info", "share_download_limit_reached", map[string]any{
				"share_id":           link.ShareID,
				"physician_id":       quotaPhysicianID,
				"weekly_limit":       limit,
				"downloads_used":     used,
				"study_instance_uid": studyUID,
			})
			http.Error(w, "weekly physician download limit reached", http.StatusTooManyRequests)
			return
		}
		quotaUsed, quotaLimit = used, limit
	}

	if err := a.streamStudyArchiveByUID(r.Context(), w, studyUID); err != nil {
		a.log("error", "share_download_failed", map[string]any{
			"share_id":           link.ShareID,
			"study_instance_uid": studyUID,
			"error":              err.Error(),
		})
		http.Error(w, "failed to download study archive", http.StatusBadGateway)
		return
	}

	a.log("info", "share_download_completed", map[string]any{
		"share_id":           link.ShareID,
		"physician_id":       quotaPhysicianID,
		"study_instance_uid": studyUID,
		"weekly_limit":       quotaLimit,
		"downloads_used":     quotaUsed,
	})
}

// loadUsableShareLink loads the link by token. On failure it writes an error
// response and returns false. It does not consume a use.
func (a *App) loadUsableShareLink(ctx context.Context, w http.ResponseWriter, rawToken string) (studyShareLinkSnapshot, bool) {
	link, err := a.studyShareLinkByToken(ctx, rawToken)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "share link not found", http.StatusNotFound)
			return studyShareLinkSnapshot{}, false
		}
		http.Error(w, "failed to load share link", http.StatusInternalServerError)
		return studyShareLinkSnapshot{}, false
	}
	if validation, denied := validateStudyShareLink(link, time.Now().UTC()); denied {
		statusCode := validation.HTTPStatus
		if statusCode == 0 {
			statusCode = http.StatusForbidden
		}
		http.Error(w, validation.Message, statusCode)
		return studyShareLinkSnapshot{}, false
	}
	return link, true
}

// shareDownloadQuotaOwner decides whose weekly professional download quota a
// download through this link is charged to. Patient links (patient_id set) have
// no quota, as patients do not have one. Physician links (no owner row) are
// charged to their creator. A physician link without a known creator is refused
// (fail closed), e.g. after the creator was deleted.
func shareDownloadQuotaOwner(link studyShareLinkSnapshot) (physicianID string, quotaApplies bool, ok bool) {
	if link.PatientID != "" {
		return "", false, true
	}
	if strings.TrimSpace(link.CreatedByPhysicianID) == "" {
		return "", false, false
	}
	return strings.TrimSpace(link.CreatedByPhysicianID), true, true
}

// writeShareChooserPage renders the page shown for downloadable links: the
// recipient picks between viewing (consumes a use) and downloading the ZIP.
func writeShareChooserPage(w http.ResponseWriter, rawToken string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, shareChooserHTML(rawToken))
}

func shareChooserHTML(rawToken string) string {
	token := url.QueryEscape(rawToken)
	return `<!doctype html><html lang="es"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width, initial-scale=1">` +
		`<title>Estudio compartido</title></head><body>` +
		`<h1>Estudio compartido</h1>` +
		`<p>Elija cómo acceder al estudio.</p>` +
		`<p><a href="` + escapeShareHTML("/share/view?t="+token) + `">Ver imágenes</a></p>` +
		`<p><a href="` + escapeShareHTML("/share/download?t="+token) + `">Descargar DICOM (ZIP)</a></p>` +
		`</body></html>`
}

var shareHTMLEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&#34;", "'", "&#39;")

func escapeShareHTML(value string) string {
	return shareHTMLEscaper.Replace(value)
}

func setShareLinkCookie(w http.ResponseWriter, r *http.Request, tokens []string, expiresAt time.Time) {
	if w == nil {
		return
	}
	tokens = uniqueTrimmedStrings(tokens)
	if len(tokens) == 0 {
		clearShareLinkCookie(w, r)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     shareLinkCookieName,
		Value:    strings.Join(tokens, shareLinkCookieSeparator),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsSecure(r),
		Expires:  expiresAt.UTC(),
		MaxAge:   int(time.Until(expiresAt).Seconds()),
	})
}

func clearShareLinkCookie(w http.ResponseWriter, r *http.Request) {
	if w == nil {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     shareLinkCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsSecure(r),
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
	})
}

func defaultStudyShareLinkDuration() time.Duration {
	return 72 * time.Hour
}
