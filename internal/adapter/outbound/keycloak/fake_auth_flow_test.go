package keycloak

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
)

// fakeAuthFlows is an in-memory Keycloak authentication API for one realm:
// the built-in browser flow, its copy, executions, subflows, execution
// configs — enough for ensureMFAFlow to run its real logic against.
type fakeAuthFlows struct {
	mu       sync.Mutex
	nextID   int
	flows    map[string][]*fakeExec // top-level or subflow alias -> children
	configs  map[string]map[string]any
	copies   int
	writes   int  // every mutating call
	dropAdds bool // accept execution adds but never store them (a broken server)
}

type fakeExec struct {
	id, display, provider, requirement, config string
	subflow                                    string // alias when this is a subflow
}

func newFakeAuthFlows() *fakeAuthFlows {
	return &fakeAuthFlows{flows: map[string][]*fakeExec{"browser": nil}, configs: map[string]map[string]any{}}
}

func (f *fakeAuthFlows) id() string { f.nextID++; return fmt.Sprintf("x%d", f.nextID) }

// copyBrowser builds Keycloak 26.0's browser flow under newName.
func (f *fakeAuthFlows) copyBrowser(newName string) {
	forms, cond := newName+" forms", newName+" Browser - Conditional OTP"
	f.flows[newName] = []*fakeExec{
		{id: f.id(), display: "Cookie", provider: "auth-cookie", requirement: "ALTERNATIVE"},
		{id: f.id(), display: forms, requirement: "ALTERNATIVE", subflow: forms},
	}
	f.flows[forms] = []*fakeExec{
		{id: f.id(), display: "Username Password Form", provider: "auth-username-password-form", requirement: "REQUIRED"},
		{id: f.id(), display: cond, requirement: "CONDITIONAL", subflow: cond},
	}
	f.flows[cond] = []*fakeExec{
		{id: f.id(), display: "Condition - user configured", provider: "conditional-user-configured", requirement: "REQUIRED"},
		{id: f.id(), display: "OTP Form", provider: providerOTPForm, requirement: "REQUIRED"},
	}
}

// list renders alias's tree depth-first, as GET .../executions does.
func (f *fakeAuthFlows) list(alias string, level int, out *[]map[string]any) {
	for _, e := range f.flows[alias] {
		row := map[string]any{"id": e.id, "displayName": e.display, "requirement": e.requirement, "level": level, "index": len(*out)}
		if e.subflow != "" {
			row["authenticationFlow"] = true
		} else {
			row["providerId"] = e.provider
		}
		if e.config != "" {
			row["authenticationConfig"] = e.config
		}
		*out = append(*out, row)
		if e.subflow != "" {
			f.list(e.subflow, level+1, out)
		}
	}
}

func (f *fakeAuthFlows) find(id string) *fakeExec {
	for _, es := range f.flows {
		for _, e := range es {
			if e.id == id {
				return e
			}
		}
	}
	return nil
}

// execs returns the flat execution list of a top-level flow, for asserts.
func (f *fakeAuthFlows) execs(alias string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	f.list(alias, 0, &out)
	return out
}

func (f *fakeAuthFlows) register(mux *http.ServeMux, realm string) {
	base := realmPath(realm, "authentication")
	h := func(pattern string, fn func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if r.Method != http.MethodGet {
				f.writes++
			}
			fn(w, r)
		})
	}
	decode := func(r *http.Request) map[string]any {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		return m
	}
	h("GET "+base+"/flows", func(w http.ResponseWriter, _ *http.Request) {
		var out []map[string]any
		for alias := range f.flows {
			out = append(out, map[string]any{"alias": alias})
		}
		b, _ := json.Marshal(out)
		writeJSON(w, http.StatusOK, string(b))
	})
	h("POST "+base+"/flows/{alias}/copy", func(w http.ResponseWriter, r *http.Request) {
		name, _ := decode(r)["newName"].(string)
		if _, ok := f.flows[name]; ok {
			writeJSON(w, http.StatusConflict, `{}`)
			return
		}
		f.copies++
		f.copyBrowser(name)
		writeJSON(w, http.StatusCreated, `{}`)
	})
	h("GET "+base+"/flows/{alias}/executions", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := f.flows[r.PathValue("alias")]; !ok {
			writeJSON(w, http.StatusNotFound, `{}`)
			return
		}
		out := []map[string]any{}
		f.list(r.PathValue("alias"), 0, &out)
		b, _ := json.Marshal(out)
		writeJSON(w, http.StatusOK, string(b))
	})
	h("PUT "+base+"/flows/{alias}/executions", func(w http.ResponseWriter, r *http.Request) {
		m := decode(r)
		e := f.find(fmt.Sprint(m["id"]))
		if e == nil {
			writeJSON(w, http.StatusNotFound, `{}`)
			return
		}
		e.requirement = fmt.Sprint(m["requirement"])
		writeJSON(w, http.StatusNoContent, ``)
	})
	h("POST "+base+"/flows/{alias}/executions/execution", func(w http.ResponseWriter, r *http.Request) {
		alias := r.PathValue("alias")
		if !f.dropAdds {
			f.flows[alias] = append(f.flows[alias], &fakeExec{id: f.id(), provider: fmt.Sprint(decode(r)["provider"]), requirement: "DISABLED"})
		}
		writeJSON(w, http.StatusCreated, `{}`)
	})
	h("POST "+base+"/flows/{alias}/executions/flow", func(w http.ResponseWriter, r *http.Request) {
		alias, sub := r.PathValue("alias"), fmt.Sprint(decode(r)["alias"])
		if _, ok := f.flows[sub]; ok {
			writeJSON(w, http.StatusConflict, `{}`)
			return
		}
		f.flows[sub] = nil
		f.flows[alias] = append(f.flows[alias], &fakeExec{id: f.id(), display: sub, requirement: "DISABLED", subflow: sub})
		writeJSON(w, http.StatusCreated, `{}`)
	})
	h("DELETE "+base+"/executions/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		for alias, es := range f.flows {
			for i, e := range es {
				if e.id == id {
					f.flows[alias] = append(es[:i:i], es[i+1:]...)
					if e.subflow != "" {
						delete(f.flows, e.subflow)
					}
					writeJSON(w, http.StatusNoContent, ``)
					return
				}
			}
		}
		writeJSON(w, http.StatusNotFound, `{}`)
	})
	h("POST "+base+"/executions/{id}/config", func(w http.ResponseWriter, r *http.Request) {
		e := f.find(r.PathValue("id"))
		if e == nil {
			writeJSON(w, http.StatusNotFound, `{}`)
			return
		}
		e.config = f.id()
		f.configs[e.config] = decode(r)
		writeJSON(w, http.StatusCreated, `{}`)
	})
	h("PUT "+base+"/config/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.configs[r.PathValue("id")] = decode(r)
		writeJSON(w, http.StatusNoContent, ``)
	})
}
