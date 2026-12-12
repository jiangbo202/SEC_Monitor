package discovery

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSECScalarParsingMatchesExactRationalArithmetic(t *testing.T) {
	for _, input := range []string{
		"0", "-0", "+1", "0012", "0x12", "1_000", "0012.5", "-0.5", "0.000001",
		".5", "1e6", "1/2", "1.0000000", "1.0000001", "9223372036854.775807",
		"-9223372036854.775808", "9223372036854.775808", "9223372036854775807",
		"", "1.+5", "1.9x", " 4 ", "1e999",
	} {
		t.Run(input, func(t *testing.T) {
			number := json.Number(input)
			r, parsed := new(big.Rat).SetString(input)
			gotShares, err := parseShares(number)
			wantShares := parsed && r.IsInt() && r.Sign() >= 0 && r.Num().IsInt64()
			if wantShares != (err == nil) || wantShares && gotShares != r.Num().Int64() {
				t.Fatalf("shares = %d, %v", gotShares, err)
			}
			if parsed {
				r.Mul(r, big.NewRat(1_000_000, 1))
			}
			wantAmount := parsed && r.IsInt() && r.Num().IsInt64()
			gotAmount, err := parseDecimalMicros(number)
			if wantAmount != (err == nil) || wantAmount && gotAmount != r.Num().Int64() {
				t.Fatalf("micros = %d, %v", gotAmount, err)
			}
		})
	}
}

func zipFile(t *testing.T, entries map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	for name, body := range entries {
		x, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := x.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseSECTickerExchange(t *testing.T) {
	in := `{"fields":["exchange","ticker","name","cik"],"data":[["Nasdaq","brk.b","Berkshire",1067983],["NYSE","BRK.A","Berkshire",1067983],["","NEXN","Nexxen International Ltd.",1849396]]}`
	recs, err := ParseSECTickerExchange(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 || recs[0].CIK != "0001067983" || recs[1].Ticker != "BRK.B" || recs[2].Exchange != "" {
		t.Fatalf("records = %#v", recs)
	}
	bad := `{"fields":["cik","name","ticker","exchange"],"data":[[1,"a","X","N"],[2,"b","X","N"]]}`
	if rows, err := ParseSECTickerExchange(strings.NewReader(bad)); err != nil || len(rows) != 2 {
		t.Fatalf("rows=%#v error=%v", rows, err)
	}
}

func TestParseSECSubmissions(t *testing.T) {
	body := `{"name":"Acme","cik":"1234","entityType":"operating","sic":"3571","sicDescription":"ELECTRONIC COMPUTERS","stateOfIncorporation":"DE","tickers":["ACME"],"exchanges":["Nasdaq"],"filings":{"recent":{"form":["10-Q","10-K/A","10-K","8-K"],"accessionNumber":["1","2","3","4"],"filingDate":["2026-05-01","2026-04-01","2025-03-01","2026-06-01"],"reportDate":["","","",""],"primaryDocument":["a","b","c","d"],"items":["","","","2.01,9.01"]}}}`
	p := zipFile(t, map[string]string{
		"CIK0000001234.json":                 body,
		"CIK0000001234-submissions-001.json": `{"accessionNumber":["ignored"]}`,
		"placeholder.txt":                    "placeholder",
	})
	z, err := OpenSafeZIP(p, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	m, err := ParseSECSubmissionsZIP(&z.Reader, ZIPParseLimits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	x := m["0000001234"]
	wantCompleted := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if x.CompanyName != "Acme" || x.SIC != 3571 || x.SICDescription != "ELECTRONIC COMPUTERS" || x.LatestAnnualForm != "10-K/A" || !x.HasBusinessCombinationItem201 || x.BusinessCombinationCompletedAt == nil || !x.BusinessCombinationCompletedAt.Equal(wantCompleted) || len(x.RecentForms) != 4 {
		t.Fatalf("metadata = %#v", x)
	}
}

func TestParseSECSubmissionsStopsOnCancellation(t *testing.T) {
	p := zipFile(t, map[string]string{"CIK0000001234.json": `{"cik":1234}`})
	z, err := zip.OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	limits := ZIPParseLimits{MaxEntryBytes: 1024, MaxTotalBytes: 1024}
	if _, err := parseSECSubmissionsZIP(ctx, &z.Reader, nil, limits); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestSECZIPParsersCountDirectoryEntriesTowardLimit(t *testing.T) {
	p := zipFile(t, map[string]string{"one/": "", "two/": ""})
	z, err := zip.OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	limits := ZIPParseLimits{MaxEntries: 1, MaxEntryBytes: 1024, MaxTotalBytes: 1024}
	_, submissionsErr := ParseSECSubmissionsZIP(&z.Reader, limits)
	_, sharesErr := ParseSECCompanyFactsZIP(&z.Reader, nil, limits)
	_, financialsErr := ParseSECFinancialFactsZIP(&z.Reader, nil, limits)
	for _, err := range []error{submissionsErr, sharesErr, financialsErr} {
		if err == nil || !strings.Contains(err.Error(), "contains 2 entries, maximum is 1") {
			t.Fatalf("expected directory entries to count toward the limit, got %v", err)
		}
	}
}

func TestSECSubmissionsIsolatesIssuerFailuresAndResolvesOnRecovery(t *testing.T) {
	ctx := context.Background()
	db := openMigratedTestDatabase(t)
	inputs := map[string]string{"CIK0000000001.json": "invalid JSON"}
	for i := 2; i <= 100; i++ {
		inputs[fmt.Sprintf("CIK%010d.json", i)] = fmt.Sprintf(`{"cik":%d}`, i)
	}
	parse := func(version string) (map[string]SecuritySourceRecord, error) {
		archive, err := zip.OpenReader(zipFile(t, inputs))
		if err != nil {
			t.Fatal(err)
		}
		defer archive.Close()
		review := newSECArchiveReview(db)
		records, err := parseSECSubmissionsWithReview(ctx, &archive.Reader, nil, ZIPParseLimits{MaxEntryBytes: 1024, MaxTotalBytes: 1 << 20}, review)
		if err != nil {
			t.Fatal(err)
		}
		return records, review.persist(ctx, db, "sec_submissions", version)
	}
	if records, err := parse("v1"); err != nil || len(records) != 99 {
		t.Fatalf("expected one quarantined issuer and 99 usable records, got %d, %v", len(records), err)
	}
	inputs["CIK0000000002.json"] = `{"cik":99}`
	if _, err := parse("v2"); err == nil {
		t.Fatal("accepted coverage below 99%")
	}
	inputs["CIK0000000001.json"] = `{"cik":1}`
	inputs["CIK0000000002.json"] = `{"cik":2}`
	if records, err := parse("v3"); err != nil || len(records) != 100 {
		t.Fatalf("recovery parsed %d, %v", len(records), err)
	}
	var count int64
	if err := db.Model(&DataQualityIncident{}).Where("domain = ? AND status = ?", "sec_submissions", DataQualityIncidentResolved).Count(&count).Error; err != nil || count != 2 {
		t.Fatalf("resolved incidents = %d, %v", count, err)
	}
}

func TestParseSECSubmissionJSONForIncrementalIssuer(t *testing.T) {
	body := `{"name":"Daily Acme","cik":1234,"sic":"3571","stateOfIncorporation":"DE","filings":{"recent":{"form":["10-K","10-Q"],"accessionNumber":["0000001234-26-000001","0000001234-26-000002"],"filingDate":["2026-03-01","2026-05-01"],"acceptanceDateTime":["2026-03-01T12:00:00.000Z","2026-05-01T12:00:00.000Z"]}}}`
	record, err := ParseSECSubmissionJSON(strings.NewReader(body), "0000001234")
	if err != nil {
		t.Fatal(err)
	}
	if record.CompanyName != "Daily Acme" || record.SIC != 3571 || record.LatestAnnualForm != "10-K" || len(record.FilingMetadata) != 2 || record.FilingMetadata[0].AcceptedAt.IsZero() {
		t.Fatalf("record = %#v", record)
	}
	if _, err := ParseSECSubmissionJSON(strings.NewReader(body), "0000009999"); err == nil {
		t.Fatal("expected requested CIK validation error")
	}
}

func TestParseSECSubmissionsAllowsEmptyName(t *testing.T) {
	body := `{"name":"","cik":1161343,"filings":{"recent":{"form":["10-K"],"filingDate":["2026-01-01"]}}}`
	p := zipFile(t, map[string]string{"CIK0001161343.json": body})
	z, err := OpenSafeZIP(p, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	records, err := ParseSECSubmissionsZIP(&z.Reader, ZIPParseLimits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if records["0001161343"].CompanyName != "" {
		t.Fatalf("record = %#v", records["0001161343"])
	}
}

func TestParseSECSubmissionsCapturesLatestBusinessCombinationCompletionDate(t *testing.T) {
	body := `{"name":"Acme","cik":"1234","filings":{"recent":{"form":["8-K","8-K/A","8-K","10-Q"],"filingDate":["2026-05-01","2026-06-02","2026-06-01","2026-06-03"],"items":["2.01","2.01","1.01","2.01"]}}}`
	p := zipFile(t, map[string]string{"CIK0000001234.json": body})
	z, err := OpenSafeZIP(p, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	m, err := ParseSECSubmissionsZIP(&z.Reader, ZIPParseLimits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	got := m["0000001234"]
	if !got.HasBusinessCombinationItem201 || got.BusinessCombinationCompletedAt == nil || !got.BusinessCombinationCompletedAt.Equal(want) {
		t.Fatalf("metadata = %#v", got)
	}
}

func TestParseSECSubmissionsRejectsInvalid(t *testing.T) {
	for _, tc := range []struct{ name, entry, body, contains string }{
		{"name", "nested/CIK0000001234.json", `{}`, "entry"},
		{"columns", "CIK0000001234.json", `{"cik":1234,"filings":{"recent":{"form":["10-K"],"accessionNumber":[],"filingDate":["2026-01-01","2026-01-02"]}}}`, "length"},
		{"empty-present-column", "CIK0000001234.json", `{"cik":1234,"filings":{"recent":{"form":["10-K"],"accessionNumber":[]}}}`, "length"},
		{"limit", "CIK0000001234.json", `{"name":"too long"}`, "limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := zipFile(t, map[string]string{tc.entry: tc.body})
			z, err := zip.OpenReader(p)
			if err != nil {
				t.Fatal(err)
			}
			defer z.Close()
			lim := int64(1 << 20)
			if tc.name == "limit" {
				lim = 2
			}
			_, err = ParseSECSubmissionsZIP(&z.Reader, ZIPParseLimits{MaxEntryBytes: lim, MaxTotalBytes: lim})
			if err == nil || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestParseSECCompanyFacts(t *testing.T) {
	body := `{"cik":1234,"facts":{"dei":{"EntityCommonStockSharesOutstanding":{"units":{"shares":[{"val":12,"end":"2026-05-31","filed":"2026-06-01","form":"10-Q","accn":"0001-26-1"},{"val":12,"end":"2026-05-31","filed":"2026-06-01","form":"10-Q","accn":"0001-26-1"}]} }},"us-gaap":{"Assets":{"units":{"USD":[{"val":9,"end":"2026-01-01","filed":"2026-01-02"}]}}}}}`
	p := zipFile(t, map[string]string{"CIK0000001234.json": body, "CIK0000009999.json": `{"cik":9999}`})
	z, err := zip.OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	facts, err := ParseSECCompanyFactsZIP(&z.Reader, map[string]struct{}{"0000001234": {}}, ZIPParseLimits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 || facts[0].Shares != 12 || facts[0].Concept != "dei:EntityCommonStockSharesOutstanding" || facts[0].SourceURL == "" {
		t.Fatalf("facts = %#v", facts)
	}
}

func TestParseSECCompanyFactsSharesJSONForIncrementalIssuer(t *testing.T) {
	body := `{"cik":1234,"facts":{"dei":{"EntityCommonStockSharesOutstanding":{"units":{"shares":[{"val":1200000,"end":"2026-05-31","filed":"2026-06-01","form":"10-Q","accn":"0000001234-26-000001"}]}}}}}`
	facts, err := ParseSECCompanyFactsSharesJSON(strings.NewReader(body), "0000001234")
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 || facts[0].Shares != 1_200_000 || facts[0].CIK != "0000001234" {
		t.Fatalf("facts = %#v", facts)
	}
}

func TestParseSECCompanyFactsSkipsInvalidShareValues(t *testing.T) {
	body := `{"cik":33185,"facts":{"us-gaap":{"CommonStockSharesOutstanding":{"units":{"shares":[{"val":1.5,"end":"2026-03-30","filed":"2026-05-01","form":"10-Q","accn":"bad"},{"val":100,"end":"2026-03-31","filed":"2026-05-01","form":"10-Q","accn":"good"}]}}}}}`
	p := zipFile(t, map[string]string{"CIK0000033185.json": body})
	z, err := zip.OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	facts, err := ParseSECCompanyFactsZIP(&z.Reader, map[string]struct{}{"0000033185": {}}, ZIPParseLimits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 || facts[0].Shares != 100 || facts[0].Accession != "good" {
		t.Fatalf("facts = %#v", facts)
	}
}

func TestParseSECCompanyFactsSkipsEmptyDocuments(t *testing.T) {
	p := zipFile(t, map[string]string{"CIK0000759828.json": `{}`})
	z, err := zip.OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	facts, err := ParseSECCompanyFactsZIP(&z.Reader, map[string]struct{}{"0000759828": {}}, ZIPParseLimits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 0 {
		t.Fatalf("facts = %#v", facts)
	}
}

func TestParseSECCompanyFactsConflictAndMalformed(t *testing.T) {
	for _, body := range []string{
		`{"cik":1234,"facts":{"dei":{"EntityCommonStockSharesOutstanding":{"units":{"shares":[{"val":1,"end":"bad","filed":"2026-01-01","accn":"x"}]}}}}}`,
		`{"cik":1234,"facts":{"dei":{"EntityCommonStockSharesOutstanding":{"units":{"shares":[{"val":1,"end":"2026-01-01","filed":"bad","accn":"x"}]}}}}}`,
		`{"cik":1234,"facts":{"dei":{"EntityCommonStockSharesOutstanding":{"units":{"shares":[{"val":1,"end":"2026-01-01","filed":"2026-01-02","accn":"x"},{"val":2,"end":"2026-01-01","filed":"2026-01-02","accn":"x"}]}}}}}`,
		`{"cik":1234,"facts":{"dei":{"EntityCommonStockSharesOutstanding":{"units":{"USD":[{"val":1,"end":"2026-01-01","filed":"2026-01-02","accn":"x"}]}}}}}`,
	} {
		p := zipFile(t, map[string]string{"CIK0000001234.json": body})
		z, err := zip.OpenReader(p)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ParseSECCompanyFactsZIP(&z.Reader, map[string]struct{}{"0000001234": {}}, ZIPParseLimits{MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20})
		z.Close()
		if err == nil {
			t.Fatalf("expected error for %s", body)
		}
	}
}

func TestParseSECCompanyFactsAggregateLimit(t *testing.T) {
	p := zipFile(t, map[string]string{
		"CIK0000001234.json": `{"cik":1234,"facts":{}}`,
		"CIK0000001235.json": `{"cik":1235,"facts":{}}`,
	})
	z, err := zip.OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	_, err = ParseSECCompanyFactsZIP(&z.Reader, map[string]struct{}{"0000001234": {}, "0000001235": {}}, ZIPParseLimits{MaxEntryBytes: 100, MaxTotalBytes: 30})
	if err == nil || !strings.Contains(err.Error(), "aggregate") {
		t.Fatalf("error = %v", err)
	}
}

func TestSECBulkSource(t *testing.T) {
	tickers := `{"fields":["cik","name","ticker","exchange"],"data":[[1234,"Acme","ACME","Nasdaq"]]}`
	sub := makeZIPBytes(t, map[string]string{"CIK0000001234.json": `{"name":"Acme","cik":1234,"sic":"3571","stateOfIncorporation":"DE","filings":{"recent":{"form":["10-Q"],"accessionNumber":["0000001234-26-000001"],"filingDate":["2026-05-01"],"acceptanceDateTime":["2026-05-01T12:34:56Z"]}}}`, "CIK0000009999.json": "invalid JSON for an unmapped issuer"})
	cf := makeZIPBytes(t, map[string]string{"CIK0000001234.json": `{"cik":1234,"facts":{"dei":{"EntityCommonStockSharesOutstanding":{"units":{"shares":[{"val":40000000,"end":"2026-03-31","filed":"2026-05-01","form":"10-Q","accn":"0000001234-26-000001"}]}}},"us-gaap":{"RevenueFromContractWithCustomerExcludingAssessedTax":{"units":{"USD":[{"val":15000000,"start":"2026-01-01","end":"2026-03-31","filed":"2026-05-01","form":"10-Q","accn":"0000001234-26-000001"}]}}}}}`})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var b []byte
		switch {
		case strings.Contains(r.URL.Path, "ticker"):
			b = []byte(tickers)
		case strings.Contains(r.URL.Path, "sub"):
			b = sub
		default:
			b = cf
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: make(http.Header), Request: r}, nil
	})}
	s := SECBulkSource{Downloader: &Downloader{Client: client, CacheDir: t.TempDir(), MaxBytes: 1 << 20}, TickerURL: "https://x.test/ticker", SubmissionsURL: "https://x.test/sub", CompanyFactsURL: "https://x.test/facts", Limits: ZIPParseLimits{MaxEntries: 10, MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20}}
	recs, v, err := s.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].SIC != 3571 || v.SHA256 == "" {
		t.Fatalf("recs/version=%#v %#v", recs, v)
	}
	facts, fv, err := s.LoadLatestShares(context.Background(), map[string]struct{}{"0000001234": {}})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 || facts[0].AcceptedAt.IsZero() || fv.Source != "sec-companyfacts-submissions" {
		t.Fatalf("facts/version=%#v %#v", facts, fv)
	}
	selection := SelectShareSnapshot(facts, nil, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	if selection.QualityStatus != QualityStatusValid {
		t.Fatalf("integrated source selection = %#v, want valid", selection)
	}
	financials, financialVersion, err := s.LoadFinancialFacts(context.Background(), map[string]struct{}{"0000001234": {}})
	if err != nil {
		t.Fatal(err)
	}
	if len(financials) != 1 || financials[0].Metric != FinancialMetricRevenue || financialVersion.Source != "sec-financialfacts" {
		t.Fatalf("financials/version=%#v %#v", financials, financialVersion)
	}
	fundamentals, err := s.LoadSecurityFundamentals(context.Background(), map[string]struct{}{"0000001234": {}}, recs, v)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(facts, fundamentals.Shares) || !reflect.DeepEqual(financials, fundamentals.FinancialFacts) || financialVersion != fundamentals.FinancialVersion {
		t.Fatalf("single-pass archive disagrees with standalone parsers: %+v", fundamentals)
	}
}

func TestSECBulkSourceSharesRequiresBothArchives(t *testing.T) {
	base := SECBulkSource{Downloader: &Downloader{}, CompanyFactsURL: "https://x.test/facts"}
	if _, _, err := base.LoadLatestShares(context.Background(), map[string]struct{}{"0000001234": {}}); err == nil || !strings.Contains(err.Error(), "submissions URL") {
		t.Fatalf("missing submissions URL error = %v", err)
	}
}

func TestSECBulkSourceSharesDefersMissingAcceptanceToLatestSelection(t *testing.T) {
	const (
		oldAccession    = "0000001234-25-000001"
		latestAccession = "0000001234-26-000001"
	)
	companyFacts := makeZIPBytes(t, map[string]string{"CIK0000001234.json": `{"cik":1234,"facts":{"dei":{"EntityCommonStockSharesOutstanding":{"units":{"shares":[{"val":10,"end":"2025-12-31","filed":"2026-01-02","form":"10-K","accn":"` + oldAccession + `"},{"val":20,"end":"2026-03-31","filed":"2026-05-01","form":"10-Q","accn":"` + latestAccession + `"}]}}}}}`})
	tests := []struct {
		name, matchedAccession, form, filed, acceptance string
		wantStatus, wantReason                          string
		wantShares                                      int64
	}{
		{name: "irrelevant historical fact is unmatched", matchedAccession: latestAccession, form: "10-Q", filed: "2026-05-01", acceptance: "2026-05-01T12:34:56Z", wantStatus: QualityStatusValid, wantReason: ReasonShareSelected, wantShares: 20},
		{name: "latest fact is unmatched", matchedAccession: oldAccession, form: "10-K", filed: "2026-01-02", acceptance: "2026-01-02T12:34:56Z", wantStatus: QualityStatusMissing, wantReason: ReasonShareAcceptedAtMissing},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			submissions := makeZIPBytes(t, map[string]string{"CIK0000001234.json": `{"name":"Acme","cik":1234,"filings":{"recent":{"form":["` + test.form + `"],"accessionNumber":["` + test.matchedAccession + `"],"filingDate":["` + test.filed + `"],"acceptanceDateTime":["` + test.acceptance + `"]}}}`})
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body := companyFacts
				if strings.Contains(r.URL.Path, "sub") {
					body = submissions
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header), Request: r}, nil
			})}
			source := SECBulkSource{Downloader: &Downloader{Client: client, CacheDir: t.TempDir(), MaxBytes: 1 << 20}, CompanyFactsURL: "https://x.test/facts", SubmissionsURL: "https://x.test/sub", Limits: ZIPParseLimits{MaxEntries: 10, MaxEntryBytes: 1 << 20, MaxTotalBytes: 1 << 20}}

			facts, version, err := source.LoadLatestShares(context.Background(), map[string]struct{}{"0000001234": {}})
			if err != nil {
				t.Fatal(err)
			}
			if len(facts) != 2 {
				t.Fatalf("facts = %#v, want two partially enriched facts", facts)
			}
			if want := testBulkVersionHash(companyFacts, submissions); version.Source != "sec-companyfacts-submissions" || version.Version != want || version.SHA256 != want {
				t.Fatalf("version = %#v, want double-archive hash %q", version, want)
			}
			selection := SelectShareSnapshot(facts, nil, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
			if selection.QualityStatus != test.wantStatus || selection.ReasonCode != test.wantReason {
				t.Fatalf("selection = %#v, want status=%q reason=%q", selection, test.wantStatus, test.wantReason)
			}
			if test.wantShares > 0 && (selection.Fact == nil || selection.Fact.Shares != test.wantShares) {
				t.Fatalf("selection fact = %#v, want shares=%d", selection.Fact, test.wantShares)
			}
		})
	}
}

func testBulkVersionHash(archives ...[]byte) string {
	combined := sha256.New()
	for _, archive := range archives {
		digest := sha256.Sum256(archive)
		combined.Write([]byte(hex.EncodeToString(digest[:]) + "\n"))
	}
	return hex.EncodeToString(combined.Sum(nil))
}

func makeZIPBytes(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for n, s := range entries {
		x, e := w.Create(n)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = x.Write([]byte(s)); e != nil {
			t.Fatal(e)
		}
	}
	if e := w.Close(); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}
