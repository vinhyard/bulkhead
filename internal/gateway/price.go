package gateway

import "github.com/vinhyard/bulkhead/internal/ledger"

// rates are prices in millionths of a dollar for a million tokens.
type rates struct{ input, write5m, write1h, read, output int64 }

// model is one model a run may use.
type model struct {
	rates
	// long replaces rates when a prompt has more than longFrom tokens. A
	// longFrom of zero means the price does not depend on the length.
	long     rates
	longFrom int64
}

// models are the only models the gateway lets through, at Anthropic's list
// prices, read on 2026-12-25 from
// https://platform.claude.com/docs/en/about-claude/pricing. A model needs its
// price here before a run can use it.
var models = map[string]model{
	"claude-opus-5-6":   {rates: rates{4_000_000, 5_000_000, 8_000_000, 200_000, 20_000_000}},
	"claude-sonnet-5-6": {rates: rates{2_000_000, 2_500_000, 4_000_000, 100_000, 10_000_000}},
	"claude-haiku-5-5": {
		rates:    rates{100_000, 125_000, 200_000, 10_000, 500_000},
		long:     rates{500_000, 625_000, 1_000_000, 50_000, 2_500_000},
		longFrom: 100_000,
	},
}

// DefaultModel is the model of a run that names none.
const DefaultModel = "claude-opus-5-6"

// Offers reports whether a run may use the named model.
func Offers(name string) bool {
	_, ok := models[name]
	return ok
}

func (m model) at(prompt int64) rates {
	if m.longFrom > 0 && prompt > m.longFrom {
		return m.long
	}
	return m.rates
}

const (
	// searchPrice is the price of one server-side web search.
	searchPrice = ledger.MicroUSD(10_000)
	perMillion  = 1_000_000
)

// Usage is what the model reported about one reply.
type Usage struct {
	Input      int64 `json:"input_tokens"`
	Write      int64 `json:"cache_creation_input_tokens"`
	Read       int64 `json:"cache_read_input_tokens"`
	Output     int64 `json:"output_tokens"`
	CacheWrite struct {
		Hour int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	ServerTools struct {
		Searches int64 `json:"web_search_requests"`
	} `json:"server_tool_use"`
	// Geo is where the model ran. Inference kept in the US costs a tenth more.
	Geo string `json:"inference_geo,omitempty"`
}

// cost is what usage comes to at list price, rounded up.
func (m model) cost(u Usage) ledger.MicroUSD {
	r := m.at(u.Input + u.Write + u.Read)
	hour := min(u.CacheWrite.Hour, u.Write)
	total := u.Input*r.input + (u.Write-hour)*r.write5m + hour*r.write1h + u.Read*r.read + u.Output*r.output
	if u.Geo == "us" {
		total = inUS(total)
	}
	return ledger.MicroUSD((total+perMillion-1)/perMillion) + ledger.MicroUSD(u.ServerTools.Searches)*searchPrice
}

// highest is the most a request can cost: every token that is not known to be
// cached is written to the cache, the dearest thing that can happen to it.
func (m model) highest(e estimate, maxTokens int64) ledger.MicroUSD {
	r := m.at(e.cached + e.fresh)
	write := max(r.input, r.write5m)
	if e.hour {
		write = r.write1h
	}
	total := e.cached*r.read + e.fresh*write + maxTokens*r.output
	if e.us {
		total = inUS(total)
	}
	return ledger.MicroUSD((total + perMillion - 1) / perMillion)
}

func inUS(price int64) int64 { return price + (price+9)/10 }

// estimate is the most tokens a prompt can have.
type estimate struct {
	cached int64 // tokens this run has just cached
	fresh  int64 // all others
	hour   bool  // fresh tokens may be cached for an hour
	us     bool  // the account keeps inference in the US
}
