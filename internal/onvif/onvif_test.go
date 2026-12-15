package onvif

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCamera answers the ONVIF a turning camera answers (the shapes are a
// TP-Link Tapo's): its clock runs an hour ahead, it names its services by
// an address of another network, and it checks the sign-in.
type fakeCamera struct {
	mu      sync.Mutex
	pass    string
	ptz     bool
	calls   []string
	presets map[string]string
	bad     int // sign-ins refused
}

var (
	reUser    = regexp.MustCompile(`<Username>([^<]*)</Username>`)
	reDigest  = regexp.MustCompile(`PasswordDigest">([^<]*)</Password>`)
	reNonce   = regexp.MustCompile(`Base64Binary">([^<]*)</Nonce>`)
	reCreated = regexp.MustCompile(`<Created[^>]*>([^<]*)</Created>`)
)

func (f *fakeCamera) signedIn(body string) bool {
	u, d, n, c := reUser.FindStringSubmatch(body), reDigest.FindStringSubmatch(body), reNonce.FindStringSubmatch(body), reCreated.FindStringSubmatch(body)
	if u == nil || d == nil || n == nil || c == nil {
		return false
	}
	at, err := time.Parse("2006-01-02T15:04:05.000Z", c[1])
	if err != nil || at.Sub(time.Now().Add(time.Hour)).Abs() > 5*time.Second { // by the camera's own clock
		return false
	}
	nonce, _ := base64.StdEncoding.DecodeString(n[1])
	h := sha1.New()
	h.Write(nonce)
	h.Write([]byte(c[1]))
	h.Write([]byte(f.pass))
	return u[1] == "cam" && base64.StdEncoding.EncodeToString(h.Sum(nil)) == d[1]
}

func (f *fakeCamera) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	body := string(b)
	_, port, _ := net.SplitHostPort(r.Host)
	env := func(inner string) {
		w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><SOAP-ENV:Envelope xmlns:SOAP-ENV="http://www.w3.org/2003/05/soap-envelope" xmlns:tt="http://www.onvif.org/ver10/schema" xmlns:tds="http://www.onvif.org/ver10/device/wsdl" xmlns:trt="http://www.onvif.org/ver10/media/wsdl" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl"><SOAP-ENV:Body>`+inner+`</SOAP-ENV:Body></SOAP-ENV:Envelope>`)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Contains(body, "<GetSystemDateAndTime ") {
		t := time.Now().Add(time.Hour).UTC()
		env(`<tds:GetSystemDateAndTimeResponse><tds:SystemDateAndTime><tt:DateTimeType>NTP</tt:DateTimeType><tt:UTCDateTime><tt:Time><tt:Hour>` + strconv.Itoa(t.Hour()) + `</tt:Hour><tt:Minute>` + strconv.Itoa(t.Minute()) + `</tt:Minute><tt:Second>` + strconv.Itoa(t.Second()) + `</tt:Second></tt:Time><tt:Date><tt:Year>` + strconv.Itoa(t.Year()) + `</tt:Year><tt:Month>` + strconv.Itoa(int(t.Month())) + `</tt:Month><tt:Day>` + strconv.Itoa(t.Day()) + `</tt:Day></tt:Date></tt:UTCDateTime></tds:SystemDateAndTime></tds:GetSystemDateAndTimeResponse>`)
		return
	}
	if !f.signedIn(body) {
		f.bad++
		w.WriteHeader(http.StatusBadRequest)
		env(`<SOAP-ENV:Fault><SOAP-ENV:Code><SOAP-ENV:Value>SOAP-ENV:Sender</SOAP-ENV:Value><SOAP-ENV:Subcode><SOAP-ENV:Value>ter:NotAuthorized</SOAP-ENV:Value></SOAP-ENV:Subcode></SOAP-ENV:Code><SOAP-ENV:Reason><SOAP-ENV:Text xml:lang="en">Authority failure</SOAP-ENV:Text></SOAP-ENV:Reason></SOAP-ENV:Fault>`)
		return
	}
	there := "http://10.9.9.9:" + port + "/onvif/service" // not the address it is reached at
	token := func() string {
		if m := regexp.MustCompile(`<PresetToken>([^<]*)</PresetToken>`).FindStringSubmatch(body); m != nil {
			return m[1]
		}
		return ""
	}
	switch {
	case strings.Contains(body, "<GetCapabilities "):
		ptz := ""
		if f.ptz {
			ptz = `<tt:PTZ><tt:XAddr>` + there + `</tt:XAddr></tt:PTZ>`
		}
		env(`<tds:GetCapabilitiesResponse><tds:Capabilities><tt:Media><tt:XAddr>` + there + `</tt:XAddr></tt:Media>` + ptz + `</tds:Capabilities></tds:GetCapabilitiesResponse>`)
	case strings.Contains(body, "<GetProfiles "):
		env(`<trt:GetProfilesResponse><trt:Profiles token="profile_1" fixed="true"><tt:Name>mainStream</tt:Name><tt:PTZConfiguration token="PTZ"><tt:NodeToken>PTZNODETOKEN</tt:NodeToken></tt:PTZConfiguration></trt:Profiles><trt:Profiles token="profile_2"><tt:Name>minorStream</tt:Name></trt:Profiles></trt:GetProfilesResponse>`)
	case strings.Contains(body, "<GetNodes "):
		env(`<tptz:GetNodesResponse><tptz:PTZNode token="PTZNODETOKEN"><tt:SupportedPTZSpaces><tt:ContinuousPanTiltVelocitySpace/></tt:SupportedPTZSpaces><tt:MaximumNumberOfPresets>8</tt:MaximumNumberOfPresets></tptz:PTZNode></tptz:GetNodesResponse>`)
	case strings.Contains(body, "<ContinuousMove "):
		m := regexp.MustCompile(`<tt:PanTilt x="([^"]*)" y="([^"]*)"/>`).FindStringSubmatch(body)
		if m == nil || !strings.Contains(body, "<ProfileToken>profile_1</ProfileToken>") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.calls = append(f.calls, "move "+m[1]+" "+m[2])
		env(`<tptz:ContinuousMoveResponse/>`)
	case strings.Contains(body, "<Stop "):
		f.calls = append(f.calls, "stop")
		env(`<tptz:StopResponse/>`)
	case strings.Contains(body, "<GetPresets "):
		list := ""
		for _, k := range []string{"1", "2", "3"} {
			if n, ok := f.presets[k]; ok {
				list += `<tptz:Preset token="` + k + `"><tt:Name>` + n + `</tt:Name></tptz:Preset>`
			}
		}
		env(`<tptz:GetPresetsResponse>` + list + `</tptz:GetPresetsResponse>`)
	case strings.Contains(body, "<SetPreset "):
		m := regexp.MustCompile(`<PresetName>([^<]*)</PresetName>`).FindStringSubmatch(body)
		k := strconv.Itoa(len(f.presets) + 1)
		f.presets[k] = m[1]
		env(`<tptz:SetPresetResponse><tptz:PresetToken>` + k + `</tptz:PresetToken></tptz:SetPresetResponse>`)
	case strings.Contains(body, "<GotoPreset "):
		f.calls = append(f.calls, "goto "+token())
		env(`<tptz:GotoPresetResponse/>`)
	case strings.Contains(body, "<RemovePreset "):
		delete(f.presets, token())
		env(`<tptz:RemovePresetResponse/>`)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func start(t *testing.T, f *fakeCamera) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	old := Ports
	Ports = []int{1, port} // the first one answers nothing
	t.Cleanup(func() { Ports = old })
	return &Client{Host: u.Hostname(), User: "cam", Pass: f.pass}
}

func TestTurnAndPlaces(t *testing.T) {
	f := &fakeCamera{pass: "s3cret & <more>", ptz: true, presets: map[string]string{}}
	c := start(t, f)
	ctx := context.Background()
	info, err := c.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Zoom || info.MaxPresets != 8 {
		t.Fatalf("info = %+v", info)
	}
	if err := c.Move(ctx, 0.6, 0, 1); err != nil {
		t.Fatal(err)
	}
	if err := c.Move(ctx, -7, 0.25, 0); err != nil { // out of range: as fast as it goes
		t.Fatal(err)
	}
	if err := c.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := c.SavePreset(ctx, "Desk & door")
	if err != nil || p.Token != "1" {
		t.Fatalf("save: %+v %v", p, err)
	}
	if _, err := c.SavePreset(ctx, "Window"); err != nil {
		t.Fatal(err)
	}
	list, err := c.Presets(ctx)
	if err != nil || len(list) != 2 || list[0].Name != "Desk & door" || list[1].Token != "2" {
		t.Fatalf("presets: %+v %v", list, err)
	}
	if err := c.Goto(ctx, "2"); err != nil {
		t.Fatal(err)
	}
	if err := c.RemovePreset(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	if list, _ = c.Presets(ctx); len(list) != 1 || list[0].Name != "Window" {
		t.Fatalf("after remove: %+v", list)
	}
	want := "move 0.600 0.000|move -1.000 0.250|stop|goto 2"
	if got := strings.Join(f.calls, "|"); got != want {
		t.Fatalf("calls = %s, want %s", got, want)
	}
	if f.bad != 0 {
		t.Fatalf("%d sign-ins refused", f.bad)
	}
}

func TestCannotTurn(t *testing.T) {
	c := start(t, &fakeCamera{pass: "x", ptz: false})
	if _, err := c.Info(context.Background()); !errors.Is(err, ErrNoPTZ) {
		t.Fatalf("err = %v, want ErrNoPTZ", err)
	}
	if err := c.Move(context.Background(), 1, 0, 0); !errors.Is(err, ErrNoPTZ) {
		t.Fatalf("move err = %v", err)
	}
}

func TestWrongPassword(t *testing.T) {
	f := &fakeCamera{pass: "right", ptz: true}
	c := start(t, f)
	c.Pass = "wrong"
	_, err := c.Info(context.Background())
	if err == nil || !strings.Contains(err.Error(), "refused the user name or password") {
		t.Fatalf("err = %v", err)
	}
}

func TestNoONVIF(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	old := Ports
	Ports = []int{port}
	defer func() { Ports = old }()
	c := &Client{Host: u.Hostname()}
	if _, err := c.Info(context.Background()); !errors.Is(err, ErrNoONVIF) {
		t.Fatalf("err = %v, want ErrNoONVIF", err)
	}
}
