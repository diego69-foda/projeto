// Package server implementa o servidor de eco opaco usado pelo detector.
package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"sipalg-detector/internal/sipmsg"
)

const MaxDatagram = 2048

type Config struct {
	Advertise string  // IP opcional anunciado em Contact/SDP
	Rate      float64 // pacotes/s por IP de origem (default 20)
	Burst     float64 // rajada máxima (default 40)
	Logf      func(format string, args ...any)
}

type bucket struct {
	tokens float64
	last   time.Time
}

// Handler transforma um datagrama recebido na resposta a enviar (ou nil para ignorar).
type Handler struct {
	cfg       Config
	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
}

func NewHandler(cfg Config) *Handler {
	if cfg.Rate <= 0 {
		cfg.Rate = 20
	}
	if cfg.Burst <= 0 {
		cfg.Burst = 40
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &Handler{cfg: cfg, buckets: map[string]*bucket{}}
}

// allow é um token bucket por IP. Remove entradas ociosas para não vazar memória.
func (h *Handler) allow(ip string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if now.Sub(h.lastSweep) > 30*time.Second {
		for k, b := range h.buckets {
			if now.Sub(b.last) > time.Minute {
				delete(h.buckets, k)
			}
		}
		h.lastSweep = now
	}
	b, ok := h.buckets[ip]
	if !ok {
		b = &bucket{tokens: h.cfg.Burst, last: now}
		h.buckets[ip] = b
	}
	b.tokens = min(h.cfg.Burst, b.tokens+now.Sub(b.last).Seconds()*h.cfg.Rate)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Respond valida o datagrama e monta o 200 OK. Devolve nil se deve ser ignorado.
func (h *Handler) Respond(raw []byte, src *net.UDPAddr, localPort int, now time.Time) []byte {
	if len(raw) > MaxDatagram {
		return nil
	}
	req, err := sipmsg.Parse(raw)
	if err != nil || req.IsResponse() {
		return nil
	}
	if !strings.HasPrefix(req.Get("user-agent"), sipmsg.UserAgentPrefix) ||
		req.CallID() == "" || len(req.GetAll("via")) == 0 {
		return nil
	}
	if !h.allow(src.IP.String(), now) {
		h.cfg.Logf("rate limit: %s", src.IP)
		return nil
	}

	resp := &sipmsg.Message{StartLine: "SIP/2.0 200 OK"}
	for _, v := range req.GetAll("via") {
		resp.Add("Via", v)
	}
	resp.Add("From", req.Get("from"))
	to := req.Get("to")
	if !strings.Contains(to, "tag=") {
		to += ";tag=" + sipmsg.RandHex(4)
	}
	resp.Add("To", to)
	resp.Add("Call-ID", req.CallID())
	resp.Add("CSeq", req.Get("cseq"))
	resp.Add("X-Seen-From", src.String())
	resp.Add("X-Seen-On", strconv.Itoa(localPort))
	resp.Add("X-Rx-B64", base64.StdEncoding.EncodeToString(raw))

	body, ctype := "", ""
	if adv := h.cfg.Advertise; adv != "" {
		resp.Add("Contact", fmt.Sprintf("<sip:echo@%s:%d>", adv, localPort))
		if req.Method() == "INVITE" {
			body, ctype = sipmsg.BuildSDP(adv, localPort+2), "application/sdp"
		}
	}
	resp.SetBody(ctype, body)
	h.cfg.Logf("%s de %s na porta %d (%d bytes)", req.Method(), src, localPort, len(raw))
	return resp.Bytes()
}

// Serve atende uma porta até ctx ser cancelado.
func Serve(ctx context.Context, conn *net.UDPConn, h *Handler) error {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-stop:
		}
	}()

	localPort := conn.LocalAddr().(*net.UDPAddr).Port
	buf := make([]byte, MaxDatagram+1)
	for {
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return nil
			}
			// No Windows, ICMP "port unreachable" de respostas anteriores chega como erro de leitura: ignorar.
			continue
		}
		if resp := h.Respond(buf[:n], src, localPort, time.Now()); resp != nil {
			conn.WriteToUDP(resp, src)
		}
	}
}
