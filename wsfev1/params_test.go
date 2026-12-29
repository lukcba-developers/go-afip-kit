package wsfev1

import (
	"context"
	"encoding/xml"
	"reflect"
	"strings"
	"testing"

	afipkit "github.com/lukcba-developers/go-afip-kit"
)

const testCUIT = 20111111112

// response wraps the content of an operation's Result element.
func response(op, content string) string {
	return envelope("<" + op + `Response xmlns="http://ar.gov.afip.dif.FEV1/"><` + op + "Result>" + content + "</" + op + "Result></" + op + "Response>")
}

// Every query, with the SOAPAction it sends and the response of the WSDL.
var queries = []struct {
	op      string
	content string
	want    any
	call    func(context.Context, *Client) (any, error)
}{
	{"FECompUltimoAutorizado", "<PtoVta>3</PtoVta><CbteTipo>11</CbteTipo><CbteNro>41</CbteNro>", int64(41),
		func(ctx context.Context, c *Client) (any, error) {
			return c.UltimoAutorizado(ctx, testToken, testCUIT, 3, 11)
		}},
	{"FEParamGetTiposCbte", "<ResultGet><CbteTipo><Id>1</Id><Desc>Factura A</Desc><FchDesde>20100917</FchDesde><FchHasta>NULL</FchHasta></CbteTipo></ResultGet>",
		[]ParamTipoCbte{{Id: 1, Desc: "Factura A", FchDesde: "20100917", FchHasta: "NULL"}},
		func(ctx context.Context, c *Client) (any, error) { return c.TiposComprobante(ctx, testToken, testCUIT) }},
	{"FEParamGetTiposIva", "<ResultGet><IvaTipo><Id>5</Id><Desc>21%</Desc><FchDesde>20090220</FchDesde><FchHasta>NULL</FchHasta></IvaTipo></ResultGet>",
		[]ParamTipoIva{{Id: 5, Desc: "21%", FchDesde: "20090220", FchHasta: "NULL"}},
		func(ctx context.Context, c *Client) (any, error) { return c.AlicuotasIVA(ctx, testToken, testCUIT) }},
	{"FEParamGetPtosVenta", "<ResultGet><PtoVenta><Nro>3</Nro><EmisionTipo>CAE</EmisionTipo><Bloqueado>N</Bloqueado><FchBaja>NULL</FchBaja></PtoVenta></ResultGet>",
		[]ParamPtoVenta{{Nro: 3, EmisionTipo: "CAE", Bloqueado: "N", FchBaja: "NULL"}},
		func(ctx context.Context, c *Client) (any, error) { return c.PuntosVenta(ctx, testToken, testCUIT) }},
	{"FEParamGetTiposDoc", "<ResultGet><DocTipo><Id>80</Id><Desc>CUIT</Desc><FchDesde>20080725</FchDesde><FchHasta>NULL</FchHasta></DocTipo></ResultGet>",
		[]ParamTipoDoc{{Id: 80, Desc: "CUIT", FchDesde: "20080725", FchHasta: "NULL"}},
		func(ctx context.Context, c *Client) (any, error) { return c.TiposDocumento(ctx, testToken, testCUIT) }},
	{"FEParamGetTiposMonedas", "<ResultGet><Moneda><Id>DOL</Id><Desc>Dolar</Desc><FchDesde>20090403</FchDesde><FchHasta>NULL</FchHasta></Moneda></ResultGet>",
		[]ParamMoneda{{Id: "DOL", Desc: "Dolar", FchDesde: "20090403", FchHasta: "NULL"}},
		func(ctx context.Context, c *Client) (any, error) { return c.TiposMonedas(ctx, testToken, testCUIT) }},
	{"FEParamGetCotizacion", "<ResultGet><MonId>DOL</MonId><MonCotiz>1450.5</MonCotiz><FchCotiz>20261228</FchCotiz></ResultGet>",
		&ParamCotizacion{MonId: "DOL", MonCotiz: "1450.5", FchCotiz: "20261228"},
		func(ctx context.Context, c *Client) (any, error) {
			return c.Cotizacion(ctx, testToken, testCUIT, afipkit.MonedaDolar)
		}},
	{"FECompTotXRequest", "<RegXReq>250</RegXReq>", 250,
		func(ctx context.Context, c *Client) (any, error) {
			return c.MaxComprobantesPerRequest(ctx, testToken, testCUIT)
		}},
}

func TestQueries(t *testing.T) {
	ctx := context.Background()
	for _, q := range queries {
		t.Run(q.op, func(t *testing.T) {
			action := wsfeNS + q.op

			ok := newActionServer(t, map[string]string{action: response(q.op, q.content)}, nil)
			got, err := q.call(ctx, testClient(ok.URL))
			if err != nil || !reflect.DeepEqual(got, q.want) {
				t.Errorf("got %+v, %v; want %+v", got, err, q.want)
			}

			rejected := newActionServer(t, map[string]string{
				action: response(q.op, "<Errors><Err><Code>600</Code><Msg>ValidacionDeToken</Msg></Err></Errors>")}, nil)
			if _, err := q.call(ctx, testClient(rejected.URL)); !afipkit.IsTokenRechazado(err) {
				t.Errorf("expected AFIP error 600, got %v", err)
			}

			if _, err := q.call(ctx, testClient("http://127.0.0.1:1")); !afipkit.IsIndeterminate(err) {
				t.Errorf("AFIP down: expected an indeterminate error, got %v", err)
			}
		})
	}
}

func TestCotizacion_NotFound(t *testing.T) {
	srv := newActionServer(t, map[string]string{actionCotizacion: response("FEParamGetCotizacion", "")}, nil)
	if got, err := testClient(srv.URL).Cotizacion(context.Background(), testToken, testCUIT, "XXX"); err == nil {
		t.Errorf("expected an error, got %+v", got)
	}
}

func TestClient_HealthCheck(t *testing.T) {
	srv := newActionServer(t, map[string]string{
		actionDummy: response("FEDummy", "<AppServer>OK</AppServer><DbServer>OK</DbServer><AuthServer>NO</AuthServer>")}, nil)
	h, err := testClient(srv.URL).HealthCheck(context.Background())
	if err != nil || h.AppServer != "OK" || h.IsOK() {
		t.Errorf("got %+v, %v; want AuthServer down", h, err)
	}
	if _, err := testClient("http://127.0.0.1:1").HealthCheck(context.Background()); err == nil {
		t.Error("expected an error with AFIP down")
	}
}

func TestNewClient_URLPerEnvironment(t *testing.T) {
	if got := NewClient(true).url(); got != prodURL {
		t.Errorf("production: %s", got)
	}
	if got := NewClient(false).url(); got != homoURL {
		t.Errorf("homologacion: %s", got)
	}
}

// The WSDL declares FEDetRequest as an xs:sequence, so the order matters.
func TestFECAEDetRequest_FollowsWSDLOrder(t *testing.T) {
	det := FECAEDetRequest{
		CondicionIVAReceptorId: 1, FchServDesde: "20260301", FchServHasta: "20260331", FchVtoPago: "20260418",
		CbtesAsoc: &CbtesAsocArray{}, Tributos: &TributosArray{}, Iva: &IvaArray{}, Opcionales: &OpcionalesArray{},
	}
	raw, err := xml.Marshal(det)
	if err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, name := range strings.Fields(`Concepto DocTipo DocNro CbteDesde CbteHasta CbteFch ImpTotal ImpTotConc
		ImpNeto ImpOpEx ImpTrib ImpIVA FchServDesde FchServHasta FchVtoPago MonId MonCotiz
		CondicionIVAReceptorId CbtesAsoc Tributos Iva Opcionales`) {
		i := strings.Index(string(raw), "<"+name+">")
		if i <= last {
			t.Errorf("%s is missing or out of order in %s", name, raw)
		}
		last = i
	}
}
