// Package onvif is the little of ONVIF that Pocket Cameras uses: finding a
// camera's ONVIF service and turning the camera (pan, tilt, zoom, and the
// places it remembers). ONVIF is what nearly every make speaks for this:
// TP-Link Tapo (port 2020), Hikvision, Dahua, Reolink, Axis, Uniview…
package onvif

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Ports are where cameras answer ONVIF, the likeliest first.
var Ports = []int{2020, 80, 8000, 8080, 8899, 5000}

// ErrNoPTZ means the camera answers ONVIF but cannot be turned.
var ErrNoPTZ = errors.New("this camera cannot be turned from here (it has no pan and tilt over ONVIF)")

// ErrNoONVIF means nothing answered ONVIF at the camera's address.
var ErrNoONVIF = errors.New("the camera does not answer ONVIF (switch ONVIF on in the camera's own settings to turn it from here)")

// Client talks to one camera.
type Client struct {
	Host string
	User string
	Pass string
	HTTP *http.Client

	mu      sync.Mutex
	device  string        // the device service address
	media   string        // the media service address
	ptz     string        // the PTZ service address ("" = none)
	profile string        // the media profile with pan and tilt
	zoom    bool          // the camera has a zoom to move
	presets int           // how many places it can remember
	offset  time.Duration // the camera's clock minus ours
	ready   bool
}

// Preset is a place the camera remembers.
type Preset struct {
	Token string `json:"token"`
	Name  string `json:"name"`
}

// Info is what a camera can do.
type Info struct {
	Zoom       bool `json:"zoom"`
	MaxPresets int  `json:"max_presets"`
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 6 * time.Second}
}

const (
	nsDevice = "http://www.onvif.org/ver10/device/wsdl"
	nsMedia  = "http://www.onvif.org/ver10/media/wsdl"
	nsPTZ    = "http://www.onvif.org/ver20/ptz/wsdl"
	nsSchema = "http://www.onvif.org/ver10/schema"
)

type fault struct {
	Text   string `xml:"Reason>Text"`
	Sub    string `xml:"Code>Subcode>Value"`
	Detail string `xml:"faultstring"`
}

// call posts one SOAP request and decodes the answer's body into out (nil: ignored).
func (c *Client) call(ctx context.Context, addr, body string, auth bool, out any) error {
	head := ""
	if auth && c.User != "" {
		nonce := make([]byte, 16)
		_, _ = rand.Read(nonce)
		c.mu.Lock()
		created := time.Now().Add(c.offset).UTC().Format("2006-01-02T15:04:05.000Z")
		c.mu.Unlock()
		h := sha1.New()
		h.Write(nonce)
		h.Write([]byte(created))
		h.Write([]byte(c.Pass))
		head = `<s:Header><Security s:mustUnderstand="1" xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"><UsernameToken>` +
			`<Username>` + esc(c.User) + `</Username>` +
			`<Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">` + base64.StdEncoding.EncodeToString(h.Sum(nil)) + `</Password>` +
			`<Nonce EncodingType="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-soap-message-security-1.0#Base64Binary">` + base64.StdEncoding.EncodeToString(nonce) + `</Nonce>` +
			`<Created xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">` + created + `</Created>` +
			`</UsernameToken></Security></s:Header>`
	}
	env := `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tt="` + nsSchema + `">` + head + `<s:Body>` + body + `</s:Body></s:Envelope>`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr, strings.NewReader(env))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/soap+xml; charset=utf-8")
	res, err := c.http().Do(req)
	if err != nil {
		return errors.New("the camera did not answer")
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if res.StatusCode == http.StatusUnauthorized {
		return errors.New("the camera refused the user name or password")
	}
	var f struct {
		Fault *fault `xml:"Body>Fault"`
	}
	_ = xml.Unmarshal(b, &f)
	if f.Fault != nil {
		why := strings.TrimSpace(f.Fault.Text)
		if why == "" {
			why = strings.TrimSpace(f.Fault.Detail)
		}
		if strings.Contains(strings.ToLower(f.Fault.Sub+why), "notauthorized") || strings.Contains(strings.ToLower(why), "not authorized") || strings.Contains(strings.ToLower(why), "authority") {
			return errors.New("the camera refused the user name or password")
		}
		if why == "" {
			why = "it refused"
		}
		return errors.New("the camera said: " + clip(why, 160))
	}
	if res.StatusCode >= 300 {
		return fmt.Errorf("the camera answered %d", res.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := xml.NewDecoder(bytes.NewReader(b)).Decode(out); err != nil {
		return errors.New("the camera's answer could not be read")
	}
	return nil
}

func esc(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// here is addr with the camera's host as we reach it (cameras behind a
// router or with two networks name themselves by another address).
func (c *Client) here(addr, fallback string) string {
	u, err := url.Parse(strings.TrimSpace(addr))
	if err != nil || u.Host == "" {
		return fallback
	}
	f, _ := url.Parse(fallback)
	port := u.Port()
	if port == "" && f != nil {
		port = f.Port()
	}
	u.Host = c.Host
	if port != "" {
		u.Host = net.JoinHostPort(c.Host, port)
	}
	if u.Path == "" {
		u.Path = "/onvif/device_service"
	}
	return u.String()
}

// connect finds the camera's ONVIF services and what it can do (once).
func (c *Client) connect(ctx context.Context) error {
	c.mu.Lock()
	ready := c.ready
	c.mu.Unlock()
	if ready {
		return nil
	}
	if c.Host == "" {
		return ErrNoONVIF
	}
	// which port answers, and what time the camera thinks it is (the sign-in
	// carries a time the camera compares with its own clock)
	type found struct {
		addr   string
		offset time.Duration
	}
	res := make([]*found, len(Ports))
	var wg sync.WaitGroup
	for i, p := range Ports {
		wg.Add(1)
		go func(i, p int) {
			defer wg.Done()
			addr := "http://" + net.JoinHostPort(c.Host, strconv.Itoa(p)) + "/onvif/device_service"
			pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			var out struct {
				Resp *struct {
					UTC struct {
						Hour   int `xml:"Time>Hour"`
						Minute int `xml:"Time>Minute"`
						Second int `xml:"Time>Second"`
						Year   int `xml:"Date>Year"`
						Month  int `xml:"Date>Month"`
						Day    int `xml:"Date>Day"`
					} `xml:"SystemDateAndTime>UTCDateTime"`
				} `xml:"Body>GetSystemDateAndTimeResponse"`
			}
			if err := c.call(pctx, addr, `<GetSystemDateAndTime xmlns="`+nsDevice+`"/>`, false, &out); err != nil || out.Resp == nil {
				return
			}
			f := &found{addr: addr}
			if t := out.Resp.UTC; t.Year > 2000 {
				cam := time.Date(t.Year, time.Month(t.Month), t.Day, t.Hour, t.Minute, t.Second, 0, time.UTC)
				f.offset = time.Until(cam)
			}
			res[i] = f
		}(i, p)
	}
	wg.Wait()
	var dev *found
	for _, f := range res {
		if f != nil {
			dev = f
			break
		}
	}
	if dev == nil {
		return ErrNoONVIF
	}
	c.mu.Lock()
	c.device, c.offset = dev.addr, dev.offset
	c.mu.Unlock()

	var caps struct {
		Media string `xml:"Body>GetCapabilitiesResponse>Capabilities>Media>XAddr"`
		PTZ   string `xml:"Body>GetCapabilitiesResponse>Capabilities>PTZ>XAddr"`
	}
	if err := c.call(ctx, dev.addr, `<GetCapabilities xmlns="`+nsDevice+`"><Category>All</Category></GetCapabilities>`, true, &caps); err != nil {
		return err
	}
	if strings.TrimSpace(caps.PTZ) == "" {
		c.mu.Lock()
		c.ready, c.ptz = true, ""
		c.mu.Unlock()
		return nil
	}
	media, ptz := c.here(caps.Media, dev.addr), c.here(caps.PTZ, dev.addr)
	var profs struct {
		Profiles []struct {
			Token string `xml:"token,attr"`
			PTZ   *struct {
				Node string `xml:"NodeToken"`
			} `xml:"PTZConfiguration"`
		} `xml:"Body>GetProfilesResponse>Profiles"`
	}
	if err := c.call(ctx, media, `<GetProfiles xmlns="`+nsMedia+`"/>`, true, &profs); err != nil {
		return err
	}
	profile := ""
	for _, p := range profs.Profiles {
		if p.PTZ != nil {
			profile = p.Token
			break
		}
	}
	if profile == "" {
		c.mu.Lock()
		c.ready, c.ptz = true, ""
		c.mu.Unlock()
		return nil
	}
	var nodes struct {
		Nodes []struct {
			Zoom    *struct{} `xml:"SupportedPTZSpaces>ContinuousZoomVelocitySpace"`
			Presets int       `xml:"MaximumNumberOfPresets"`
		} `xml:"Body>GetNodesResponse>PTZNode"`
	}
	_ = c.call(ctx, ptz, `<GetNodes xmlns="`+nsPTZ+`"/>`, true, &nodes)
	c.mu.Lock()
	c.media, c.ptz, c.profile, c.ready = media, ptz, profile, true
	if len(nodes.Nodes) > 0 {
		c.zoom, c.presets = nodes.Nodes[0].Zoom != nil, nodes.Nodes[0].Presets
	}
	c.mu.Unlock()
	return nil
}

// ptzCall is one PTZ request for the camera's profile.
func (c *Client) ptzCall(ctx context.Context, name, inner string, out any) error {
	if err := c.connect(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	addr, profile := c.ptz, c.profile
	c.mu.Unlock()
	if addr == "" {
		return ErrNoPTZ
	}
	return c.call(ctx, addr, `<`+name+` xmlns="`+nsPTZ+`"><ProfileToken>`+esc(profile)+`</ProfileToken>`+inner+`</`+name+`>`, true, out)
}

// Info is what the camera can do; ErrNoPTZ when it cannot be turned.
func (c *Client) Info(ctx context.Context) (Info, error) {
	if err := c.connect(ctx); err != nil {
		return Info{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ptz == "" {
		return Info{}, ErrNoPTZ
	}
	return Info{Zoom: c.zoom, MaxPresets: c.presets}, nil
}

func unit(v float64) string {
	if v > 1 {
		v = 1
	}
	if v < -1 {
		v = -1
	}
	return strconv.FormatFloat(v, 'f', 3, 64)
}

// Move starts turning the camera: x right (+) or left, y up (+) or down, z
// zooming in (+) or out, each -1…1 for how fast. It turns until Stop.
func (c *Client) Move(ctx context.Context, x, y, z float64) error {
	v := `<tt:PanTilt x="` + unit(x) + `" y="` + unit(y) + `"/>`
	c.mu.Lock()
	zoom := c.zoom
	c.mu.Unlock()
	if zoom && z != 0 {
		v += `<tt:Zoom x="` + unit(z) + `"/>`
	}
	return c.ptzCall(ctx, "ContinuousMove", `<Velocity>`+v+`</Velocity>`, nil)
}

// Stop stops the camera where it is.
func (c *Client) Stop(ctx context.Context) error {
	return c.ptzCall(ctx, "Stop", `<PanTilt>true</PanTilt><Zoom>true</Zoom>`, nil)
}

// Presets are the places the camera remembers.
func (c *Client) Presets(ctx context.Context) ([]Preset, error) {
	var out struct {
		Presets []struct {
			Token string `xml:"token,attr"`
			Name  string `xml:"Name"`
		} `xml:"Body>GetPresetsResponse>Preset"`
	}
	if err := c.ptzCall(ctx, "GetPresets", "", &out); err != nil {
		return nil, err
	}
	list := make([]Preset, 0, len(out.Presets))
	for _, p := range out.Presets {
		if p.Token == "" {
			continue
		}
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = "Place " + p.Token
		}
		list = append(list, Preset{Token: p.Token, Name: name})
	}
	return list, nil
}

// SavePreset remembers where the camera looks now under a name.
func (c *Client) SavePreset(ctx context.Context, name string) (Preset, error) {
	var out struct {
		Token string `xml:"Body>SetPresetResponse>PresetToken"`
	}
	if err := c.ptzCall(ctx, "SetPreset", `<PresetName>`+esc(name)+`</PresetName>`, &out); err != nil {
		return Preset{}, err
	}
	return Preset{Token: strings.TrimSpace(out.Token), Name: name}, nil
}

// Goto turns the camera to a place it remembers.
func (c *Client) Goto(ctx context.Context, token string) error {
	return c.ptzCall(ctx, "GotoPreset", `<PresetToken>`+esc(token)+`</PresetToken>`, nil)
}

// RemovePreset forgets a place.
func (c *Client) RemovePreset(ctx context.Context, token string) error {
	return c.ptzCall(ctx, "RemovePreset", `<PresetToken>`+esc(token)+`</PresetToken>`, nil)
}
