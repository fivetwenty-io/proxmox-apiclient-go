package pdm_test

import (
	"encoding/json"
	"testing"

	pbsconfig "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pbs/config"
	pdmconfig "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pdm/config"
	pdmpbs "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pdm/pbs"
	pdmpve "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pdm/pve"
	pdmremotes "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pdm/remotes"
)

// TestRealmUpdates_AcceptNullData proves that a saved realm update succeeds.
// The PBS and PDM specs declare the realm configuration as the response, but
// the handlers return nothing, so the body is {"data":null}. The generated
// calls used to report that as "empty data in response".
func TestRealmUpdates_AcceptNullData(t *testing.T) {
	t.Parallel()

	cli, _ := newRawWireTestServer(t, rawWireRespNoData)
	pdmSvc := pdmconfig.New(cli)
	pbsSvc := pbsconfig.New(cli)
	ctx := t.Context()

	calls := map[string]func() error{
		"pdm pam":    func() error { return pdmSvc.UpdateAccessPam(ctx, nil) },
		"pdm":        func() error { return pdmSvc.UpdateAccessPdm(ctx, nil) },
		"pbs ad":     func() error { return pbsSvc.UpdateAccessAd(ctx, "r", nil) },
		"pbs ldap":   func() error { return pbsSvc.UpdateAccessLdap(ctx, "r", nil) },
		"pbs openid": func() error { return pbsSvc.UpdateAccessOpenid(ctx, "r", nil) },
		"pbs pam":    func() error { return pbsSvc.UpdateAccessPam(ctx, nil) },
		"pbs":        func() error { return pbsSvc.UpdateAccessPbs(ctx, nil) },
	}

	for name, call := range calls {
		err := call()
		if err != nil {
			t.Errorf("%s: unexpected error: %v", name, err)
		}
	}
}

// TestTLSProbes_ReturnOutcome proves that the three certificate probes hand
// back the outcome in both of its JSON forms. The PDM spec declares null for
// them, which used to drop the certificate the caller asked for.
func TestTLSProbes_ReturnOutcome(t *testing.T) {
	t.Parallel()

	outcomes := []string{
		`"TrustedCertificate"`,
		`{"UntrustedCertificate":{"filename":"pve.pem","fingerprint":"AA:BB"}}`,
	}

	for _, want := range outcomes {
		cli, _ := newRawWireTestServer(t, `{"data":`+want+`}`)
		ctx := t.Context()

		pbsOut, err := pdmpbs.New(cli).CreateProbeTls(ctx, &pdmpbs.CreateProbeTlsParams{Hostname: "h"})
		if err != nil {
			t.Fatalf("pbs probe: %v", err)
		}

		pveOut, err := pdmpve.New(cli).CreateProbeTls(ctx, &pdmpve.CreateProbeTlsParams{Hostname: "h"})
		if err != nil {
			t.Fatalf("pve probe: %v", err)
		}

		remoteOut, err := pdmremotes.New(cli).CreateRemoteProbeCertificate(ctx, "r",
			&pdmremotes.CreateRemoteProbeCertificateParams{Node: "n"})
		if err != nil {
			t.Fatalf("remote probe: %v", err)
		}

		for name, got := range map[string]json.RawMessage{
			"pbs":    *pbsOut,
			"pve":    *pveOut,
			"remote": *remoteOut,
		} {
			if string(got) != want {
				t.Errorf("%s probe = %s, want %s", name, got, want)
			}
		}
	}
}
