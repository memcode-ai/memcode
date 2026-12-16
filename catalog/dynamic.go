package catalog

import (
	"sort"
	"sync"
)

// Dynamic registration: a credential source that discovers its models at
// runtime (Amazon Bedrock) registers the ones the shipped catalog does not
// know, so a new model can be selected without a memcode release. A model the
// catalog DOES know is never re-registered — it stays one canonical entry with
// one more serving source (LookupBedrock maps the source's id onto it).

var dynamic struct {
	sync.RWMutex
	byOwner map[string]map[string]CatalogModel // owner → id → model
}

// Conservative limits for a dynamic model whose registrar established none.
// A dynamic entry with Window 0 would otherwise fall through ContextWindow's
// substring family rules and the global default — values that belong to
// unrelated shipped models (a "kimi-k2" rule, a 200K default) and can be far
// larger than what the source actually serves. Registrars should pass real
// (documented or user-overridden) limits; these only close the gap.
const (
	DynamicAssumedWindow    = 32768
	DynamicAssumedMaxOutput = 4096
)

// RegisterDynamic replaces the models registered by owner (a source name).
// Entries whose id or label collides with a shipped model, alias, or another
// owner's entry are skipped: a dynamic model can never shadow a real one.
// An entry without a window or max output gets the Dynamic* assumptions, so
// no dynamic model ever inherits an unrelated model's limits.
func RegisterDynamic(owner string, models []CatalogModel) {
	dynamic.Lock()
	defer dynamic.Unlock()
	if dynamic.byOwner == nil {
		dynamic.byOwner = map[string]map[string]CatalogModel{}
	}
	set := map[string]CatalogModel{}
	for _, m := range models {
		if m.ID == "" || shippedName(m.ID) || (m.Label != "" && shippedName(m.Label)) {
			continue
		}
		if m.Label == "" {
			m.Label = m.ID
		}
		taken := false
		for o, other := range dynamic.byOwner {
			if o == owner {
				continue
			}
			if prev, ok := other[m.ID]; ok && prev.Vendor != m.Vendor {
				taken = true // the same id meaning a different model elsewhere
			}
		}
		if taken {
			continue
		}
		if m.Window <= 0 {
			m.Window = DynamicAssumedWindow
		}
		if m.MaxOutput <= 0 {
			m.MaxOutput = DynamicAssumedMaxOutput
		}
		if m.MaxOutput > m.Window {
			m.MaxOutput = m.Window
		}
		m.Dynamic, m.Pinnable = true, true
		set[m.ID] = m
	}
	dynamic.byOwner[owner] = set
}

// UnregisterDynamic drops every model owner registered.
func UnregisterDynamic(owner string) {
	dynamic.Lock()
	defer dynamic.Unlock()
	delete(dynamic.byOwner, owner)
}

func shippedName(n string) bool {
	_, a := modelCatalog.byID[n]
	_, b := modelCatalog.byLabel[n]
	_, c := modelCatalog.byAlias[n]
	return a || b || c
}

func lookupDynamic(idOrLabel string) (CatalogModel, bool) {
	dynamic.RLock()
	defer dynamic.RUnlock()
	for _, set := range dynamic.byOwner {
		if m, ok := set[idOrLabel]; ok {
			return m, true
		}
		for _, m := range set {
			if m.Label == idOrLabel {
				return m, true
			}
		}
	}
	return CatalogModel{}, false
}

// dynamicModels returns every registered model once, sorted by group then name.
func dynamicModels() []CatalogModel {
	dynamic.RLock()
	defer dynamic.RUnlock()
	seen := map[string]bool{}
	var out []CatalogModel
	for _, set := range dynamic.byOwner {
		for id, m := range set {
			if !seen[id] {
				seen[id] = true
				out = append(out, m)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Group != out[j].Group {
			return out[i].Group < out[j].Group
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// bedrockPrefix is the Bedrock provider prefix of each catalog vendor.
var bedrockPrefix = map[string]string{"anthropic": "anthropic", "openai": "openai", "grok": "xai"}

// LookupBedrock maps an Amazon Bedrock foundation-model id onto the shipped
// catalog entry that is EXACTLY that model: "<vendor-prefix>.<catalog id>"
// (anthropic.claude-opus-5-5 → claude-opus-5-5), or an id the entry lists in
// its `bedrock` field. Anything else — another version, a variant, a retired
// alias — is not the same model and is not mapped.
func LookupBedrock(bedrockID string) (CatalogModel, bool) {
	for _, m := range modelCatalog.file.Models {
		for _, b := range m.Bedrock {
			if b == bedrockID {
				return m, true
			}
		}
		if p, ok := bedrockPrefix[m.Vendor]; ok && bedrockID == p+"."+m.ID {
			return m, true
		}
	}
	return CatalogModel{}, false
}

// IsDynamic reports whether a model id/label resolves only to a runtime-registered entry.
func IsDynamic(idOrLabel string) bool {
	m, ok := LookupModel(idOrLabel)
	return ok && m.Dynamic
}
