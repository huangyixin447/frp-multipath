package multipath

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagementCreatesAndImportsLocalTarget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	static := EndpointPair{Name: "existing", Credential: strings.Repeat("ab12", 16)}
	statePath := func() string {
		dir := t.TempDir()
		requireOK(t, os.Chmod(dir, 0o700))
		return filepath.Join(dir, "state.json")
	}
	start := func(config *ManagementConfig) (Relay, *RelayListener, string) {
		t.Helper()
		relay := Relay{Name: "test", Address: addr(localPort(t, true)), TCPAddress: addr(localPort(t, false))}
		file := filepath.Join(t.TempDir(), "relay.json")
		raw, err := json.Marshal(ServerConfig{Listen: relay.Address, TCPListen: relay.TCPAddress, Pairs: []EndpointPair{static}, Management: config})
		requireOK(t, err)
		requireOK(t, os.WriteFile(file, raw, 0o600))
		listener, err := Listen(ctx, file)
		requireOK(t, err)
		t.Cleanup(func() { _ = listener.Close() })
		return relay, listener, file
	}
	firstRelay, first, config := start(&ManagementConfig{StateFile: statePath()})
	firstRelay.Name = "first"
	previousKey := strings.Repeat("ef12", 16)
	previousPath := statePath()
	previousState := `[{"name":"saved-before-upgrade","credential":"` + previousKey + `","synced":false}]`
	requireOK(t, os.WriteFile(previousPath, []byte(previousState), 0o600))
	secondRelay, second, secondConfig := start(&ManagementConfig{StateFile: previousPath})
	secondRelay.Name = "second"
	relays := []Relay{firstRelay, secondRelay}
	endpoint := func(name, role, key string) (*Client, chan inbound) {
		t.Helper()
		data := make(chan inbound, 8)
		client, err := NewClient(ClientConfig{Relays: relays, Credential: key, Target: name, Role: role}, func(payload []byte, datagram bool) {
			data <- inbound{append([]byte(nil), payload...), datagram}
		})
		requireOK(t, err)
		client.Start(ctx)
		return client, data
	}
	oldBack, oldReceive := endpoint(static.Name, "backend", static.Credential)
	oldFront, _ := endpoint(static.Name, "ingress", static.Credential)
	until(t, func() bool { return len(oldBack.Ready()) == 4 && len(oldFront.Ready()) == 4 })
	checkDelivery(t, oldFront, oldReceive, 4, false)

	wantEndpoints := map[string]string{
		"first": firstRelay.Address, "first/tcp": firstRelay.TCPAddress,
		"second": secondRelay.Address, "second/tcp": secondRelay.TCPAddress,
	}
	for _, path := range oldFront.Stats() {
		if path.Endpoint != wantEndpoints[path.Name] {
			t.Fatalf("path %q shows endpoint %q, expected %q", path.Name, path.Endpoint, wantEndpoints[path.Name])
		}
	}

	send := func(listener *RelayListener, method, suffix string, value any) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(value)
		requireOK(t, err)
		r := httptest.NewRequest(method, managementAPI+suffix, strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		listener.Dashboard().ServeHTTP(w, r)
		return w
	}
	info := send(first, http.MethodGet, "", nil)
	var listing struct {
		Ports relayListenPorts
	}
	requireOK(t, json.Unmarshal(info.Body.Bytes(), &listing))
	if listing.Ports.UDP != first.Addr().(*net.UDPAddr).Port || listing.Ports.TCP != first.tcp.Addr().(*net.TCPAddr).Port {
		t.Fatal("dashboard did not show the actual relay listener ports")
	}
	readCredential := func(listener *RelayListener, name, want string) {
		t.Helper()
		w := send(listener, http.MethodGet, "/targets/"+name, nil)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("credential response can be cached")
		}
		if want == "" {
			if w.Code != http.StatusNotFound {
				t.Fatalf("lookup of missing target returned HTTP %d", w.Code)
			}
			return
		}
		if w.Code != http.StatusOK {
			t.Fatalf("credential lookup returned HTTP %d", w.Code)
		}
		var got managedTarget
		requireOK(t, json.Unmarshal(w.Body.Bytes(), &got))
		if got.Name != name || got.Credential != want {
			t.Fatal("lookup returned the wrong credential")
		}
	}
	readCredential(first, static.Name, static.Credential)
	readCredential(second, "saved-before-upgrade", previousKey)
	readCredential(first, "unknown", "")
	w := send(first, http.MethodPost, "", map[string]string{"name": "new-pc"})
	if w.Code != http.StatusOK {
		t.Fatalf("create returned HTTP %d", w.Code)
	}
	var issued managedTarget
	requireOK(t, json.Unmarshal(w.Body.Bytes(), &issued))
	if _, exists := second.admin.active.Load().credentials[issued.Name]; exists {
		t.Fatal("creation changed another relay")
	}
	for range 2 {
		if w := send(second, http.MethodPost, "/import", issued); w.Code != http.StatusNoContent {
			t.Fatalf("paste returned HTTP %d", w.Code)
		}
	}
	wrong := managedTarget{Name: issued.Name, Credential: strings.Repeat("cd34", 16)}
	if w := send(second, http.MethodPost, "/import", wrong); w.Code != http.StatusConflict {
		t.Fatalf("different key returned HTTP %d", w.Code)
	}
	listed := httptest.NewRecorder()
	second.Dashboard().ServeHTTP(listed, httptest.NewRequest(http.MethodGet, managementAPI, nil))
	if !strings.Contains(listed.Body.String(), issued.Name) || strings.Contains(listed.Body.String(), issued.Credential) {
		t.Fatal("target listing did not return only target metadata")
	}
	newBack, newReceive := endpoint(issued.Name, "backend", issued.Credential)
	newFront, _ := endpoint(issued.Name, "ingress", issued.Credential)
	until(t, func() bool { return len(newBack.Ready()) == 4 && len(newFront.Ready()) == 4 })
	checkDelivery(t, newFront, newReceive, 4, true)
	checkDelivery(t, oldFront, oldReceive, 4, false)
	for _, path := range oldFront.Stats() {
		if path.Reconnects != 0 {
			t.Fatal("creating a target reconnected an existing session")
		}
	}
	edit := func(listener *RelayListener, name string, replacement managedTarget, status int) {
		t.Helper()
		w := send(listener, http.MethodPatch, "/targets/"+name, replacement)
		if w.Code != status {
			t.Fatalf("edit %q returned HTTP %d, want %d", name, w.Code, status)
		}
	}
	remove := func(listener *RelayListener, name string, status int) {
		t.Helper()
		w := send(listener, http.MethodDelete, "/targets/"+name, nil)
		if w.Code != status {
			t.Fatalf("delete %q returned HTTP %d, want %d", name, w.Code, status)
		}
	}
	if got := second.admin.active.Load().credentials["saved-before-upgrade"]; got != previousKey {
		t.Fatal("pre-upgrade dashboard target was lost")
	}
	edit(second, issued.Name, managedTarget{Name: static.Name}, http.StatusConflict)
	edit(second, issued.Name, managedTarget{Name: issued.Name, Credential: static.Credential}, http.StatusConflict)
	edit(second, issued.Name, wrong, http.StatusNoContent)
	readCredential(second, issued.Name, wrong.Credential)
	readCredential(first, issued.Name, issued.Credential)
	until(t, func() bool { return len(newBack.Ready()) == 2 && len(newFront.Ready()) == 2 })
	checkDelivery(t, newFront, newReceive, 2, true)
	checkDelivery(t, oldFront, oldReceive, 4, false)

	edit(first, static.Name, managedTarget{Name: "renamed"}, http.StatusNoContent)
	readCredential(first, "renamed", static.Credential)
	readCredential(first, static.Name, "")
	until(t, func() bool { return len(oldBack.Ready()) == 2 && len(oldFront.Ready()) == 2 })
	renamedBack, renamedReceive := endpoint("renamed", "backend", static.Credential)
	renamedFront, _ := endpoint("renamed", "ingress", static.Credential)
	until(t, func() bool { return len(renamedBack.Ready()) == 2 && len(renamedFront.Ready()) == 2 })
	checkDelivery(t, renamedFront, renamedReceive, 2, false)
	remove(first, "renamed", http.StatusNoContent)
	until(t, func() bool { return len(renamedBack.Ready()) == 0 && len(renamedFront.Ready()) == 0 })
	remove(first, "renamed", http.StatusNotFound)
	remove(second, static.Name, http.StatusNoContent)
	readCredential(second, static.Name, "")
	until(t, func() bool { return len(oldBack.Ready()) == 0 && len(oldFront.Ready()) == 0 })

	for _, file := range []string{config, secondConfig} {
		base, tc, err := relayConfig(file)
		requireOK(t, err)
		if base.credentials[static.Name] != static.Credential {
			t.Fatal("dashboard changed the original configuration file")
		}
		reloaded, err := openManagement(base, tc)
		requireOK(t, err)
		keys := reloaded.active.Load().credentials
		if keys[static.Name] != "" || keys["renamed"] != "" {
			t.Fatal("deleted file or dashboard target reappeared on reload")
		}
		if file == config && keys[issued.Name] != issued.Credential {
			t.Fatal("another relay's edit changed the credential on this relay")
		}
		if file == secondConfig && (keys[issued.Name] != wrong.Credential || keys["saved-before-upgrade"] != previousKey) {
			t.Fatal("updated and migrated keys did not survive reload")
		}
	}
}
