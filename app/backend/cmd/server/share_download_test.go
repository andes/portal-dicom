package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestShareDownloadQuotaOwner(t *testing.T) {
	cases := []struct {
		name          string
		link          studyShareLinkSnapshot
		wantPhysician string
		wantQuota     bool
		wantOK        bool
	}{
		{
			name:   "patient link has no professional quota",
			link:   studyShareLinkSnapshot{PatientID: "patient-1"},
			wantOK: true,
		},
		{
			name:          "physician link is charged to its creator",
			link:          studyShareLinkSnapshot{CreatedByPhysicianID: "physician-1"},
			wantPhysician: "physician-1",
			wantQuota:     true,
			wantOK:        true,
		},
		{
			name: "physician link without known creator is refused (fail closed)",
			link: studyShareLinkSnapshot{},
		},
		{
			name: "blank creator is treated as unknown",
			link: studyShareLinkSnapshot{CreatedByPhysicianID: "   "},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPhysician, gotQuota, gotOK := shareDownloadQuotaOwner(tc.link)
			if gotPhysician != tc.wantPhysician || gotQuota != tc.wantQuota || gotOK != tc.wantOK {
				t.Fatalf("got (%q, %v, %v), want (%q, %v, %v)",
					gotPhysician, gotQuota, gotOK, tc.wantPhysician, tc.wantQuota, tc.wantOK)
			}
		})
	}
}

func TestShareChooserHTMLLinksToViewAndDownload(t *testing.T) {
	page := shareChooserHTML("abc-123")
	for _, want := range []string{
		`href="/share/view?t=abc-123"`,
		`href="/share/download?t=abc-123"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("chooser page missing %s:\n%s", want, page)
		}
	}
}

func TestShareChooserHTMLEscapesToken(t *testing.T) {
	page := shareChooserHTML(`"><script>alert(1)</script>`)
	if strings.Contains(page, "<script") {
		t.Fatalf("token was not escaped into the chooser page:\n%s", page)
	}
}

func TestPatientStudyShareRequestParsesAllowDownload(t *testing.T) {
	var req PatientStudyShareRequest
	if err := json.Unmarshal([]byte(`{"viewer":"stone","channel":"share","allow_download":true}`), &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !req.AllowDownload {
		t.Fatalf("allow_download not parsed")
	}

	var defaults PatientStudyShareRequest
	if err := json.Unmarshal([]byte(`{"viewer":"stone"}`), &defaults); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if defaults.AllowDownload {
		t.Fatalf("allow_download must default to false (view-only links)")
	}
}

func TestShareLinkDownloadActionIsPublicAuditedAndMetered(t *testing.T) {
	act, ok := actionCatalog[ActionShareLinkDownload]
	if !ok {
		t.Fatalf("%s missing from actionCatalog", ActionShareLinkDownload)
	}
	if string(act.ID) != "share_link.download" {
		t.Fatalf("action id = %q, want share_link.download", act.ID)
	}
	if act.Mutating {
		t.Fatalf("download is a GET and must not be marked mutating")
	}
	if !act.Auditable || !act.Metered {
		t.Fatalf("download must be audited and metered")
	}
	publicSubject := false
	for _, subject := range act.Subjects {
		if subject == SubjectPublic {
			publicSubject = true
		}
	}
	if !publicSubject {
		t.Fatalf("download must be reachable by the public subject (recipient without session)")
	}
}
