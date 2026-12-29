package wsfev1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	afipkit "github.com/lukcba-developers/go-afip-kit"
	"github.com/lukcba-developers/go-afip-kit/wsaa"
)

func detResponse(cab, det string) string {
	return envelope(`<FECAESolicitarResponse xmlns="http://ar.gov.afip.dif.FEV1/"><FECAESolicitarResult><FeCabResp>` + cab +
		`</FeCabResp><FeDetResp><FECAEDetResponse>` + det + `</FECAEDetResponse></FeDetResp></FECAESolicitarResult></FECAESolicitarResponse>`)
}

const aprobado15 = `<CbteDesde>15</CbteDesde><CbteHasta>15</CbteHasta><Resultado>A</Resultado><CAE>76123456789012</CAE><CAEFchVto>20261030</CAEFchVto>`

// The caller may log or persist the solicitud: SolicitarCAE must not leave the
// WSAA credentials in it.
func TestSolicitarCAE_DoesNotModifyRequest(t *testing.T) {
	srv := newActionServer(t, map[string]string{actionCAESolicitar: detResponse("", aprobado15)}, nil)
	sol := solicitudFacturaC()
	before, _ := json.Marshal(sol)
	tok := &wsaa.TokenAcceso{Token: "SECRETO1", Sign: "SECRETO2"}
	if _, err := testClient(srv.URL).SolicitarCAE(context.Background(), tok, 20111111112, sol); err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(sol)
	if string(before) != string(after) {
		t.Errorf("the solicitud was modified: %s", after)
	}
}

func TestAuth_IsRedactedWhenPrinted(t *testing.T) {
	req := FECAESolicitarRequest{Auth: Auth{Token: "SECRETO1", Sign: "SECRETO2", Cuit: 20111111112}}
	for _, format := range []string{"%v", "%+v", "%#v"} {
		if out := fmt.Sprintf(format, req); strings.Contains(out, "SECRETO") {
			t.Errorf("%s prints the credentials: %s", format, out)
		}
		if out := fmt.Sprintf(format, &req.Auth); strings.Contains(out, "SECRETO") {
			t.Errorf("%s prints the credentials: %s", format, out)
		}
	}
}

// Only the first detail of the response is read, so a batch would silently
// lose the CAE of the rest.
func TestSolicitarCAE_RejectsBatches(t *testing.T) {
	var n int32
	srv := newActionServer(t, map[string]string{actionCAESolicitar: detResponse("", aprobado15)}, map[string]*int32{actionCAESolicitar: &n})
	sol := solicitudFacturaC()
	second := sol.FeCAEReq.FeDetReq[0]
	second.CbteDesde, second.CbteHasta = 16, 16
	sol.FeCAEReq.FeDetReq = append(sol.FeCAEReq.FeDetReq, second)
	sol.FeCAEReq.FeCabReq.CantReg = 2
	_, err := testClient(srv.URL).SolicitarCAE(context.Background(), testToken, 20111111112, sol)
	if !errors.Is(err, ErrLoteNoSoportado) || afipkit.IsIndeterminate(err) {
		t.Fatalf("expected ErrLoteNoSoportado, got %v", err)
	}
	if atomic.LoadInt32(&n) != 0 {
		t.Error("the batch must not reach AFIP")
	}
}

func TestSolicitarCAE_UnusableAnswersAreIndeterminate(t *testing.T) {
	cases := map[string]string{
		"empty Resultado":    detResponse("", `<CbteDesde>15</CbteDesde><CbteHasta>15</CbteHasta>`),
		"unknown Resultado":  detResponse("", `<CbteDesde>15</CbteDesde><CbteHasta>15</CbteHasta><Resultado>P</Resultado><CAE>76123456789012</CAE>`),
		"another number":     detResponse("", strings.ReplaceAll(aprobado15, ">15<", ">16<")),
		"approved, no CAE":   detResponse("", `<CbteDesde>15</CbteDesde><CbteHasta>15</CbteHasta><Resultado>A</Resultado>`),
		"approved, blankCAE": detResponse("", `<CbteDesde>15</CbteDesde><CbteHasta>15</CbteHasta><Resultado>A</Resultado><CAE> </CAE>`),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newActionServer(t, map[string]string{actionCAESolicitar: body}, nil)
			_, err := testClient(srv.URL).SolicitarCAE(context.Background(), testToken, 20111111112, solicitudFacturaC())
			if !errors.Is(err, afipkit.ErrIncompleteResponse) || !afipkit.IsIndeterminate(err) {
				t.Errorf("expected ErrIncompleteResponse, got %v", err)
			}
		})
	}
}

func TestSolicitarCAE_RejectedWithoutObservations(t *testing.T) {
	srv := newActionServer(t, map[string]string{actionCAESolicitar: detResponse("", `<CbteDesde>15</CbteDesde><CbteHasta>15</CbteHasta><Resultado>R</Resultado>`)}, nil)
	res, err := testClient(srv.URL).SolicitarCAE(context.Background(), testToken, 20111111112, solicitudFacturaC())
	if !errors.Is(err, ErrRechazadoSinObservaciones) || afipkit.IsIndeterminate(err) {
		t.Fatalf("expected ErrRechazadoSinObservaciones, got %v", err)
	}
	if res == nil || res.Resultado != "R" {
		t.Errorf("expected the result with Resultado R, got %+v", res)
	}
}

func TestRecuperar_UnusableAnswers(t *testing.T) {
	t.Run("without CAE", func(t *testing.T) {
		body := strings.Replace(consultarOK, "76123456789012", "", 1)
		srv := newActionServer(t, map[string]string{actionCompConsultar: envelope(body)}, nil)
		_, found, err := testClient(srv.URL).Recuperar(context.Background(), testToken, 20111111112, 3, 11, 15, esperadoFacturaC())
		if found || !errors.Is(err, afipkit.ErrIncompleteResponse) {
			t.Errorf("found=%v err=%v", found, err)
		}
	})
	t.Run("another number", func(t *testing.T) {
		body := strings.NewReplacer("<CbteDesde>15<", "<CbteDesde>14<", "<CbteHasta>15<", "<CbteHasta>14<").Replace(consultarOK)
		srv := newActionServer(t, map[string]string{actionCompConsultar: envelope(body)}, nil)
		_, found, err := testClient(srv.URL).Recuperar(context.Background(), testToken, 20111111112, 3, 11, 15, esperadoFacturaC())
		if found || !errors.Is(err, ErrComprobanteNoCoincide) {
			t.Errorf("found=%v err=%v", found, err)
		}
	})
	t.Run("NaN never matches", func(t *testing.T) {
		body := strings.Replace(consultarOK, "<ImpTotal>15000<", "<ImpTotal>NaN<", 1)
		srv := newActionServer(t, map[string]string{actionCompConsultar: envelope(body)}, nil)
		esperado := esperadoFacturaC()
		esperado.ImpTotal = "NaN"
		if _, found, err := testClient(srv.URL).Recuperar(context.Background(), testToken, 20111111112, 3, 11, 15, esperado); found || err == nil {
			t.Errorf("found=%v err=%v", found, err)
		}
	})
}

func TestValidate_AmountSyntax(t *testing.T) {
	set := func(total, neto, base string) *FECAESolicitarRequest {
		r := validRequest()
		det := &r.FeCAEReq.FeDetReq[0]
		det.ImpTotal, det.ImpNeto, det.Iva.AlicIva[0].BaseImp = total, neto, base
		return r
	}
	for name, r := range map[string]*FECAESolicitarRequest{
		"NaN":         set("NaN", "NaN", "NaN"),
		"infinity":    set("Inf", "Inf", "Inf"),
		"exponent":    set("1.21e4", "1e4", "1e4"),
		"hexadecimal": set("0x2F44", "0x2710", "0x2710"),
		"3 decimals":  set("12100.001", "10000.001", "10000.001"),
		"14 digits":   set("12345678901234.00", "12345678901234.00", "12345678901234.00"),
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
	for _, cotiz := range []string{"1", "1.00", "1.000000", "1385.250000"} {
		r := validRequest()
		r.FeCAEReq.FeDetReq[0].MonCotiz = cotiz
		if err := r.Validate(); err != nil {
			t.Errorf("MonCotiz %s: %v", cotiz, err)
		}
	}
	for _, cotiz := range []string{"NaN", "Inf", "1.0000001", "0", ""} {
		r := validRequest()
		r.FeCAEReq.FeDetReq[0].MonCotiz = cotiz
		if err := r.Validate(); err == nil {
			t.Errorf("MonCotiz %q: expected a validation error", cotiz)
		}
	}
}
