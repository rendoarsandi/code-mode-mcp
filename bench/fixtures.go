package bench

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// FixtureGroundTruth captures the exact expected answers for the generated
// synthetic benchmark repository so accuracy checks have zero guesswork.
type FixtureGroundTruth struct {
	RootDir string

	// Expected callers of ChargePayment (file -> enclosing function names)
	ChargePaymentCallers map[string][]string

	// Expected Go symbols in internal/orders/service.go (subset verified)
	GoRequiredSymbols []string

	// Expected multi-language symbols by file
	LangSymbols map[string][]string

	// Expected files referencing LegacyConfig
	LegacyConfigFiles []string

	// Expected grepFn matches for "auditLog("
	AuditLogEnclosingFns []string
}

// CreateFixtureRepo builds a realistic, self-contained multi-language benchmark
// repository in a fresh temporary directory. It includes:
//   - A working Go module (`go test ./...` passes initially, except optional bug mode)
//   - A ~550-line Go service file (`internal/orders/service.go`) with many methods
//   - 12 Go modules referencing `LegacyConfig` (for discovery & bulk refactor tasks)
//   - Cross-file `ChargePayment` callers plus deliberate comment/string decoys
//   - TypeScript, Python, Rust, and Smali files for multi-language symbol accuracy
func CreateFixtureRepo(withTaxBug bool) (*FixtureGroundTruth, func(), error) {
	dir, err := os.MkdirTemp("", "code-mode-bench-repo-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }

	write := func(rel, content string) error {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		return os.WriteFile(full, []byte(content), 0o644)
	}

	if err := write("go.mod", "module benchapp\n\ngo 1.23\n"); err != nil {
		cleanup()
		return nil, nil, err
	}

	if err := write("internal/config/config.go", `package config

// LegacyConfig holds runtime settings for benchapp services.
type LegacyConfig struct {
	Env            string
	TaxBasisPoints int
	MaxRetries     int
	EnableAudit    bool
}

func DefaultLegacyConfig() LegacyConfig {
	return LegacyConfig{
		Env:            "prod",
		TaxBasisPoints: 825, // 8.25%
		MaxRetries:     3,
		EnableAudit:    true,
	}
}
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	if err := write("internal/billing/gateway.go", `package billing

import "fmt"

// ChargePayment executes a payment capture against the upstream gateway.
// Note: ChargePayment must be idempotent for identical orderID values.
func ChargePayment(orderID string, cents int64) (string, error) {
	if orderID == "" || cents <= 0 {
		return "", fmt.Errorf("invalid capture args: order=%q cents=%d", orderID, cents)
	}
	return fmt.Sprintf("txn_%s_%d", orderID, cents), nil
}

func RefundPayment(txnID string, cents int64) error {
	if txnID == "" || cents <= 0 {
		return fmt.Errorf("invalid refund")
	}
	return nil
}
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	if err := write("internal/audit/log.go", `package audit

import "fmt"

var Entries []string

func Record(kind, msg string) {
	Entries = append(Entries, fmt.Sprintf("%s:%s", kind, msg))
}
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	// Build a realistic ~550-line service file with 25+ methods so readSmart / readFn shine.
	taxExpr := "(subtotalCents * int64(s.cfg.TaxBasisPoints)) / 10000"
	if withTaxBug {
		// Deliberate off-by-10x bug (dividing by 1000 instead of 10000) for live bugfix task.
		taxExpr = "(subtotalCents * int64(s.cfg.TaxBasisPoints)) / 1000"
	}

	var svc strings.Builder
	svc.WriteString(`package orders

import (
	"fmt"
	"strings"

	"benchapp/internal/audit"
	"benchapp/internal/billing"
	"benchapp/internal/config"
)

type Order struct {
	ID            string
	CustomerID    string
	SubtotalCents int64
	TaxCents      int64
	TotalCents    int64
	TransactionID string
	Status        string
}

type OrderService struct {
	cfg    config.LegacyConfig
	orders map[string]*Order
}

func NewOrderService(cfg config.LegacyConfig) *OrderService {
	return &OrderService{
		cfg:    cfg,
		orders: make(map[string]*Order),
	}
}

func auditLog(tag, msg string) {
	audit.Record(tag, msg)
}

// ComputeTaxCents calculates sales tax from basis points (10000 bp = 100%).
func (s *OrderService) ComputeTaxCents(subtotalCents int64) int64 {
	if subtotalCents <= 0 {
		return 0
	}
	return ` + taxExpr + `
}

// CreateOrder validates an order, computes tax, and charges the payment gateway.
func (s *OrderService) CreateOrder(id, customerID string, subtotalCents int64) (*Order, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("missing order id")
	}
	if subtotalCents <= 0 {
		return nil, fmt.Errorf("subtotal must be positive")
	}
	tax := s.ComputeTaxCents(subtotalCents)
	total := subtotalCents + tax
	txnID, err := billing.ChargePayment(id, total)
	if err != nil {
		return nil, err
	}
	ord := &Order{
		ID:            id,
		CustomerID:    customerID,
		SubtotalCents: subtotalCents,
		TaxCents:      tax,
		TotalCents:    total,
		TransactionID: txnID,
		Status:        "paid",
	}
	s.orders[id] = ord
	auditLog("order.created", id)
	return ord, nil
}

// RetryCharge retries a failed payment capture.
// Decoy comment mentioning ChargePayment without actually calling it.
func (s *OrderService) RetryCharge(id string) (string, error) {
	ord, ok := s.orders[id]
	if !ok {
		return "", fmt.Errorf("order not found: %s", id)
	}
	txn, err := billing.ChargePayment(ord.ID, ord.TotalCents)
	if err != nil {
		return "", err
	}
	ord.TransactionID = txn
	ord.Status = "paid"
	auditLog("order.retried", id)
	return txn, nil
}

func (s *OrderService) CancelOrder(id string) error {
	ord, ok := s.orders[id]
	if !ok {
		return fmt.Errorf("order not found")
	}
	if err := billing.RefundPayment(ord.TransactionID, ord.TotalCents); err != nil {
		return err
	}
	ord.Status = "cancelled"
	auditLog("order.cancelled", id)
	return nil
}

func (s *OrderService) GetOrder(id string) (*Order, bool) {
	ord, ok := s.orders[id]
	return ord, ok
}
`)

	// Generate 24 realistic helper/reporting methods to make service.go ~520 lines.
	for i := 1; i <= 24; i++ {
		fmt.Fprintf(&svc, `
// ReportMetric%02d aggregates order telemetry bucket %02d for analytics export.
func (s *OrderService) ReportMetric%02d(prefix string) map[string]int64 {
	stats := map[string]int64{
		"count":    0,
		"subtotal": 0,
		"tax":      0,
		"total":    0,
	}
	for id, ord := range s.orders {
		if prefix != "" && !strings.HasPrefix(id, prefix) {
			continue
		}
		stats["count"]++
		stats["subtotal"] += ord.SubtotalCents
		stats["tax"] += ord.TaxCents
		stats["total"] += ord.TotalCents
	}
	return stats
}
`, i, i, i)
	}

	if err := write("internal/orders/service.go", svc.String()); err != nil {
		cleanup()
		return nil, nil, err
	}

	if err := write("internal/orders/service_test.go", `package orders

import (
	"testing"

	"benchapp/internal/config"
)

func TestCreateOrderAndTax(t *testing.T) {
	svc := NewOrderService(config.DefaultLegacyConfig())
	ord, err := svc.CreateOrder("ord-100", "cust-1", 10000) // $100.00 @ 8.25% => $8.25 (825 cents)
	if err != nil {
		t.Fatalf("CreateOrder failed: %v", err)
	}
	if ord.TaxCents != 825 {
		t.Fatalf("expected TaxCents=825, got %d", ord.TaxCents)
	}
	if ord.TotalCents != 10825 {
		t.Fatalf("expected TotalCents=10825, got %d", ord.TotalCents)
	}
}

func TestCancelOrder(t *testing.T) {
	svc := NewOrderService(config.DefaultLegacyConfig())
	if _, err := svc.CreateOrder("ord-200", "cust-2", 2000); err != nil {
		t.Fatalf("CreateOrder failed: %v", err)
	}
	if err := svc.CancelOrder("ord-200"); err != nil {
		t.Fatalf("CancelOrder failed: %v", err)
	}
	ord, ok := svc.GetOrder("ord-200")
	if !ok || ord.Status != "cancelled" {
		t.Fatalf("expected cancelled order, got %+v", ord)
	}
}
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	// Additional caller file + decoy comment file
	if err := write("internal/subscriptions/renew.go", `package subscriptions

import (
	"benchapp/internal/billing"
	"benchapp/internal/config"
)

type Renewer struct {
	Cfg config.LegacyConfig
}

func (r *Renewer) RenewMonthly(subID string, cents int64) (string, error) {
	// Actually calls ChargePayment
	return billing.ChargePayment("sub-"+subID, cents)
}

func DescribeChargeFlow() string {
	// Decoy: ChargePayment mentioned in comment only (not an actual call)
	return "Subscriptions invoke payment capture during monthly billing"
}
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	// 10 more Go modules referencing LegacyConfig (total 12+ Go files referencing LegacyConfig)
	legacyFiles := []string{
		"internal/config/config.go",
		"internal/orders/service.go",
		"internal/orders/service_test.go",
		"internal/subscriptions/renew.go",
	}
	moduleNames := []string{
		"auth", "cache", "catalog", "dispatch", "inventory",
		"metrics", "notify", "pricing", "shipping", "webhook",
	}
	for idx, mod := range moduleNames {
		rel := fmt.Sprintf("internal/modules/%s.go", mod)
		legacyFiles = append(legacyFiles, rel)
		extraCall := ""
		if mod == "webhook" {
			extraCall = `
// HandleManualCapture triggers an out-of-band capture.
func HandleManualCapture(orderID string, cents int64) (string, error) {
	return billing.ChargePayment(orderID, cents)
}
`
		}
		importBilling := ""
		if mod == "webhook" {
			importBilling = "\n\t\"benchapp/internal/billing\""
		}
		modTitle := ""
		if len(mod) > 0 {
			_, size := utf8.DecodeRuneInString(mod)
			modTitle = strings.ToUpper(mod[:size]) + mod[size:]
		}
		content := fmt.Sprintf(`package modules

import (%s
	"fmt"
	"benchapp/internal/config"
)

type %sWorker struct {
	ID  int
	Cfg config.LegacyConfig
}

func New%sWorker(cfg config.LegacyConfig) *%sWorker {
	return &%sWorker{ID: %d, Cfg: cfg}
}

func (w *%sWorker) Summary() string {
	return fmt.Sprintf("%s:env=%%s:retries=%%d", w.Cfg.Env, w.Cfg.MaxRetries)
}
%s`, importBilling, modTitle, modTitle, modTitle, modTitle, idx+1, modTitle, mod, extraCall)

		if err := write(rel, content); err != nil {
			cleanup()
			return nil, nil, err
		}
	}

	// Multi-language fixture files (TS, Python, Rust, Smali) for symbol & readFn accuracy + multi-lang discovery
	if err := write("web/client.ts", `export interface CheckoutPayload {
  orderId: string;
  subtotalCents: number;
  currency: "USD" | "EUR";
}

export const DEFAULT_TAX_BP = 825;

export class CheckoutClient {
  private readonly baseUrl: string;

  constructor(baseUrl: string) {
    this.baseUrl = baseUrl;
  }

  async submitOrder(payload: CheckoutPayload): Promise<string> {
    const res = await fetch(this.baseUrl + "/orders", {
      method: "POST",
      body: JSON.stringify(payload),
    });
    return res.text();
  }
}

export function formatMoney(cents: number): string {
  return "$" + (cents / 100).toFixed(2);
}
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	if err := write("scripts/reconcile.py", `TAX_BASIS_POINTS = 825

class LedgerReconciler:
    def __init__(self, env: str):
        self.env = env

    def compute_tax(self, subtotal_cents: int) -> int:
        return (subtotal_cents * TAX_BASIS_POINTS) // 10000

async def sync_batch(order_ids: list[str]) -> int:
    return len(order_ids)
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	if err := write("native/pricing.rs", `pub struct TaxCalculator {
    pub basis_points: u64,
}

impl TaxCalculator {
    pub fn make_calculator(basis_points: u64) -> Self {
        Self { basis_points }
    }

    pub fn calculate(&self, subtotal_cents: u64) -> u64 {
        (subtotal_cents * self.basis_points) / 10_000
    }
}

pub fn round_cents(val: u64) -> u64 {
    val
}
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	if err := write("android/PaymentHelper.smali", `.class public Lcom/benchapp/PaymentHelper;
.super Ljava/lang/Object;

.method public constructor <init>()V
    .locals 0
    invoke-direct {p0}, Ljava/lang/Object;-><init>()V
    return-void
.end method

.method public compute(I)I
    .locals 1
    mul-int/lit8 v0, p1, 0x2
    return v0
.end method

.method public compute(Ljava/lang/String;)V
    .locals 0
    return-void
.end method
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	gt := &FixtureGroundTruth{
		RootDir: dir,
		ChargePaymentCallers: map[string][]string{
			"internal/orders/service.go":      {"CreateOrder", "RetryCharge"},
			"internal/subscriptions/renew.go": {"RenewMonthly"},
			"internal/modules/webhook.go":     {"HandleManualCapture"},
		},
		GoRequiredSymbols: []string{
			"Order", "OrderService", "NewOrderService", "auditLog",
			"ComputeTaxCents", "CreateOrder", "RetryCharge", "CancelOrder", "GetOrder",
		},
		LangSymbols: map[string][]string{
			"web/client.ts":               {"CheckoutClient", "submitOrder", "formatMoney", "DEFAULT_TAX_BP"},
			"scripts/reconcile.py":        {"LedgerReconciler", "compute_tax", "sync_batch"},
			"native/pricing.rs":           {"make_calculator", "calculate", "round_cents"},
			"android/PaymentHelper.smali": {"<init>()V", "compute(I)I", "compute(Ljava/lang/String;)V"},
		},
		LegacyConfigFiles:    legacyFiles,
		AuditLogEnclosingFns: []string{"auditLog", "CreateOrder", "RetryCharge", "CancelOrder"},
	}
	return gt, cleanup, nil
}

// HighFanoutFixtureTruth describes a 40-file Go repository with >50 grep hits
// and >30 distinct callers so offline benchmarks exercise high-fanout search
// defaults (fs.grepMany=200, fs.callers=60), multi-file fs.replaceAll, and the
// 10,000-byte MCP inline envelope cap.
type HighFanoutFixtureTruth struct {
	RootDir           string
	MatchingFiles     int
	UntouchedFiles    int
	ExpectedGrepHits  int
	ExpectedCallers   int
	ExpectedDecoyHits int
}

// CreateHighFanoutFixtureRepo creates a compiling Go module with 35 files
// referencing NormalizeVenue (72 total line hits, 35 distinct callers), plus
// NormalizeVenueExtra identifier decoys and 5 untouched utility files.
func CreateHighFanoutFixtureRepo() (*HighFanoutFixtureTruth, func(), error) {
	dir, err := os.MkdirTemp("", "code-mode-bench-highfanout-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }

	write := func(rel, content string) error {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		return os.WriteFile(full, []byte(content), 0o644)
	}

	if err := write("go.mod", "module highfanout\n\ngo 1.23\n"); err != nil {
		cleanup()
		return nil, nil, err
	}

	if err := write("internal/core/venue.go", `package core

import "strings"

// NormalizeVenue canonicalizes an exchange venue string.
func NormalizeVenue(v string) string {
	s := strings.ToLower(strings.TrimSpace(v))
	if s == "" {
		return "polymarket"
	}
	return s
}

// NormalizeVenueExtra is a decoy symbol that wholeWord renames must preserve.
func NormalizeVenueExtra(v string) string {
	return "extra:" + NormalizeVenue(v)
}
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	if err := write("internal/core/venue_test.go", `package core

import "testing"

func TestVenueHelpers(t *testing.T) {
	if got := NormalizeVenue("  Predict "); got != "predict" {
		t.Fatalf("got %q", got)
	}
	if got := NormalizeVenueExtra("Predict"); got != "extra:predict" {
		t.Fatalf("extra got %q", got)
	}
}
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	// 33 service files, each with 1 caller function containing 2 NormalizeVenue lines + 1 decoy line.
	// Total across repo:
	// - Matching files: 2 (venue.go + venue_test.go) + 33 (svc_01..svc_33) = 35 files
	// - NormalizeVenue whole-word line hits: 3 (venue.go: comment, def, call inside Extra) + 1 (venue_test.go) + 66 (33*2) = 70 line hits (72 token hits? No: 1 per line = 70 lines)
	// - Distinct callers (skipping definition & comments): 1 (NormalizeVenueExtra) + 1 (TestVenueHelpers) + 33 (HandleVenue01..33) = 35 callers
	const svcFiles = 33
	for i := 1; i <= svcFiles; i++ {
		rel := fmt.Sprintf("internal/svc/svc_%02d.go", i)
		src := fmt.Sprintf(`package svc

import "highfanout/internal/core"

func HandleVenue%02d(primary, fallback string) string {
	a := core.NormalizeVenue(primary)
	b := core.NormalizeVenue(fallback)
	if a == b {
		return core.NormalizeVenueExtra(a)
	}
	return a + ":" + b
}
`, i)
		if err := write(rel, src); err != nil {
			cleanup()
			return nil, nil, err
		}
	}

	if err := write("internal/svc/svc_test.go", `package svc

import "testing"

func TestHandleVenue01(t *testing.T) {
	if got := HandleVenue01("Predict", "Polymarket"); got != "predict:polymarket" {
		t.Fatalf("got %q", got)
	}
}
`); err != nil {
		cleanup()
		return nil, nil, err
	}

	// 5 untouched utility files (40 matching+untouched Go files + svc_test.go) to verify skip behavior.
	const untouched = 5
	for i := 1; i <= untouched; i++ {
		rel := fmt.Sprintf("internal/util/u_%02d.go", i)
		src := fmt.Sprintf("package util\n\nfunc Helper%02d(x int) int { return x + %d }\n", i, i)
		if err := write(rel, src); err != nil {
			cleanup()
			return nil, nil, err
		}
	}

	return &HighFanoutFixtureTruth{
		RootDir:           dir,
		MatchingFiles:     2 + svcFiles, // 35 files
		UntouchedFiles:    untouched + 1,
		ExpectedGrepHits:  3 + 1 + svcFiles*2, // 70 whole-word line hits
		ExpectedCallers:   2 + svcFiles,       // 35 distinct callers
		ExpectedDecoyHits: 2 + 1 + svcFiles,   // 36 NormalizeVenueExtra lines
	}, cleanup, nil
}