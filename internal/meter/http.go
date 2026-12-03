package meter

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tym83/cozyai/internal/rating"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

type HTTP struct {
	Service *Service
	Auth    Authenticator
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func failure(w http.ResponseWriter, code int, name string, err error) {
	reply(w, code, map[string]any{"error": map[string]string{"code": name, "message": err.Error()}})
}
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}
func (h *HTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, err := h.Auth.Authenticate(r)
	if err != nil {
		failure(w, 401, "unauthorized", fmt.Errorf("authentication failed"))
		return
	}
	path := r.URL.Path
	if path == "/internal/meter/v1/intervals" && r.Method == http.MethodPost {
		h.ingest(w, r, p)
		return
	}
	if path == "/internal/v1/admission" && r.Method == http.MethodPost {
		if !p.Internal {
			failure(w, 403, "forbidden", fmt.Errorf("internal role required"))
			return
		}
		var input AdmissionRequest
		if err = decode(w, r, &input); err != nil {
			failure(w, 400, "invalid_request", err)
			return
		}
		out, err := h.Service.Admit(r.Context(), input, time.Now())
		if err != nil {
			failure(w, 503, "admission_unavailable", err)
			return
		}
		reply(w, 200, out)
		return
	}
	if path == "/v1/usage/allocation" && r.Method == http.MethodGet {
		if !p.Internal && !p.Billing {
			failure(w, 403, "forbidden", fmt.Errorf("billing or internal role required"))
			return
		}
		h.allocation(w, r)
		return
	}
	if !p.Billing {
		failure(w, 403, "forbidden", fmt.Errorf("billing role required"))
		return
	}
	switch {
	case path == "/v1/billing/balance-updates" && r.Method == http.MethodPost:
		var u store.BalanceUpdate
		if err = decode(w, r, &u); err != nil {
			break
		}
		valid := regexp.MustCompile(`^-?[0-9]{1,15}(\.[0-9]{1,9})?$`)
		if u.IdempotencyKey == "" || strings.HasPrefix(u.IdempotencyKey, "charge/") || u.Tenant == "" || !valid.MatchString(string(u.Amount)) || !regexp.MustCompile(`^[A-Z]{3}$`).MatchString(u.Currency) || u.Source == "" || u.Source == store.LedgerSourceMeter || !u.CreatedAt.IsZero() {
			err = fmt.Errorf("invalid balance update")
			break
		}
		value, e := rating.ParseDecimal(string(u.Amount))
		if e != nil {
			err = e
			break
		}
		if u.Kind != store.BalanceTopUp && u.Kind != store.BalanceRefund && u.Kind != store.BalanceAdjustment {
			err = fmt.Errorf("invalid balance update kind")
			break
		}
		if u.Kind != store.BalanceAdjustment && value.Sign() <= 0 {
			err = fmt.Errorf("topups and refunds must be positive")
			break
		}
		b, e := h.Service.Store.Apply(r.Context(), u)
		if e != nil {
			err = e
			break
		}
		reply(w, 200, b)
		return
	case strings.HasPrefix(path, "/v1/billing/balances/") && r.Method == http.MethodGet:
		b, e := h.Service.Store.Get(r.Context(), strings.TrimPrefix(path, "/v1/billing/balances/"))
		if e != nil {
			err = e
			break
		}
		reply(w, 200, b)
		return
	case path == "/v1/usage/report" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		q := r.URL.Query()
		from, e := time.Parse(time.RFC3339Nano, q.Get("from"))
		if e != nil {
			err = e
			break
		}
		to, e := time.Parse(time.RFC3339Nano, q.Get("to"))
		if e != nil {
			err = e
			break
		}
		report, e := h.Service.Report(r.Context(), q.Get("tenant"), from, to)
		if e != nil {
			err = e
			break
		}
		if r.Method == http.MethodPost {
			if to.After(time.Now().Add(-time.Minute)) {
				err = fmt.Errorf("period must end at least one minute ago")
				break
			}
			data, e := json.Marshal(report)
			if e != nil {
				err = e
				break
			}
			if err = h.Service.Store.ClosePeriod(r.Context(), store.ClosedPeriod{Tenant: report.Tenant, Start: from, End: to, Report: data}); err != nil {
				break
			}
		}
		if r.Method == http.MethodPost {
			report, err = h.Service.Report(r.Context(), q.Get("tenant"), from, to)
			if err != nil {
				break
			}
		}
		switch q.Get("format") {
		case "aep":
			reply(w, 200, AEPFeed(report))
		case "usagereport":
			reply(w, 200, UsageReportView(report))
		default:
			reply(w, 200, report)
		}
		return
	case path == "/v1/usage/export" && r.Method == http.MethodGet:
		q := r.URL.Query()
		limit := 1000
		if q.Get("limit") != "" {
			limit, err = strconv.Atoi(q.Get("limit"))
			if err != nil {
				break
			}
		}
		stream := store.ExportStream(q.Get("stream"))
		if limit < 1 || limit > 1000 || q.Get("consumer") == "" || (stream != store.StreamTokens && stream != store.StreamIntervals) {
			err = fmt.Errorf("invalid export parameters")
			break
		}
		out, e := h.Service.Export(r.Context(), q.Get("consumer"), stream, limit, time.Now())
		if e != nil {
			err = e
			break
		}
		reply(w, 200, out)
		return
	case path == "/v1/usage/export/ack" && r.Method == http.MethodPost:
		var input struct {
			Consumer string             `json:"consumer"`
			Stream   store.ExportStream `json:"stream"`
			At       time.Time          `json:"at"`
			ID       string             `json:"id"`
		}
		if err = decode(w, r, &input); err != nil {
			break
		}
		if input.Consumer == "" || input.At.After(time.Now().Add(-time.Minute)) || (input.Stream != store.StreamIntervals && input.Stream != store.StreamTokens) {
			err = fmt.Errorf("invalid export acknowledgement")
			break
		}
		if err = h.Service.Store.AdvanceWatermark(r.Context(), input.Consumer, input.Stream, store.Watermark{At: input.At, ID: input.ID}); err != nil {
			break
		}
		reply(w, 200, map[string]bool{"ok": true})
		return
	case path == "/v1/usage/reconciliations" && r.Method == http.MethodGet:
		out, e := h.Service.Store.ListReconciliations(r.Context(), r.URL.Query().Get("cluster"), 100)
		if e != nil {
			err = e
			break
		}
		reply(w, 200, out)
		return
	default:
		http.NotFound(w, r)
		return
	}
	code := 400
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrCurrencyMismatch) {
		code = 409
	}
	if errors.Is(err, store.ErrNotFound) {
		code = 404
	}
	failure(w, code, "request_failed", err)
}
func (h *HTTP) ingest(w http.ResponseWriter, r *http.Request, p Principal) {
	if p.Cluster == "" || p.Tenant == "" {
		failure(w, 403, "forbidden", fmt.Errorf("cluster credential required"))
		return
	}
	// Legacy interval arrays remain accepted. The envelope also carries the
	// independent API event stream through the only public ingest route.
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if err != nil {
		failure(w, 400, "invalid_request", err)
		return
	}
	var batch struct {
		Intervals []usage.IntervalUsage  `json:"intervals"`
		Lifecycle []store.LifecycleEvent `json:"lifecycle"`
	}
	if strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
		err = json.Unmarshal(raw, &batch.Intervals)
	} else {
		err = json.Unmarshal(raw, &batch)
	}
	if err != nil || len(batch.Intervals) > 10000 || len(batch.Lifecycle) > 10000 {
		failure(w, 400, "invalid_request", fmt.Errorf("invalid ingest batch"))
		return
	}
	for _, iv := range batch.Intervals {
		if iv.Tenant != p.Tenant || iv.WorkloadCluster != p.Cluster {
			failure(w, 403, "forbidden", fmt.Errorf("cluster or tenant mismatch"))
			return
		}
		if err = iv.Validate(); err != nil || iv.Sequence < 1 || iv.GPUCount < 0 || iv.CPUMillis < 0 || iv.MemoryBytes < 0 || iv.StorageBytes < 0 || iv.Start.IsZero() {
			failure(w, 400, "invalid_interval", fmt.Errorf("invalid interval %s", iv.IntervalID))
			return
		}
		existing, e := h.Service.Store.GetInterval(r.Context(), iv.IntervalID)
		if e != nil && !errors.Is(e, store.ErrNotFound) {
			failure(w, 503, "store_unavailable", e)
			return
		}
		if e == nil && (existing.Tenant != p.Tenant || existing.WorkloadCluster != p.Cluster) {
			failure(w, 409, "interval_conflict", fmt.Errorf("interval belongs to another cluster"))
			return
		}
	}
	for _, e := range batch.Lifecycle {
		if e.WorkloadCluster != p.Cluster || e.ObjectUID == "" || e.At.IsZero() {
			failure(w, 403, "invalid_lifecycle", fmt.Errorf("invalid lifecycle identity"))
			return
		}
	}
	ack := make([]string, 0, len(batch.Intervals))
	for _, iv := range batch.Intervals {
		if _, err = h.Service.Store.UpsertInterval(r.Context(), iv); err != nil {
			failure(w, 503, "store_unavailable", err)
			return
		}
		ack = append(ack, fmt.Sprintf("%s#%d", iv.IntervalID, iv.Sequence))
	}
	if err = h.Service.Store.RecordLifecycle(r.Context(), batch.Lifecycle); err != nil {
		failure(w, 503, "store_unavailable", err)
		return
	}
	reply(w, 200, map[string]any{"acked": ack})
}
