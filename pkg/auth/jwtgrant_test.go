/*
 * Copyright 2026 InfAI (CC SES)
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *    http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package auth_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SENERGY-Platform/automation-engine/pkg/auth"
)

func testKeyPem(t *testing.T) string {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// With assertion keys the token of a user comes from the JWT authorization grant: the assertion
// is posted instead of requested_subject.
func TestTokenExchangeUsesJWTGrantWithKeys(t *testing.T) {
	var form map[string][]string
	keycloak := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		token := strings.TrimPrefix(auth.UnsignedToken("alice"), "Bearer ")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": token, "expires_in": 300})
	}))
	defer keycloak.Close()
	keys, err := auth.LoadAssertionKeys(testKeyPem(t))
	if err != nil {
		t.Fatal(err)
	}
	token, err := auth.NewJWTGrant(keycloak.URL, "engine", "secret", keys).Token("alice")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, "Bearer ") {
		t.Fatalf("bearer token: %.30v", token)
	}
	if len(form["grant_type"]) != 1 || form["grant_type"][0] != "urn:ietf:params:oauth:grant-type:jwt-bearer" ||
		len(form["client_id"]) != 1 || form["client_id"][0] != "engine" ||
		len(form["assertion"]) != 1 || len(form["requested_subject"]) != 0 {
		t.Fatalf("jwt grant form: %v", form)
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.Split(form["assertion"][0], ".")[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	if claims["sub"] != "alice" || claims["iss"] != "https://jwt-grant.invalid/engine" {
		t.Fatalf("assertion claims: %v", claims)
	}
}

func TestLoadAssertionKeys(t *testing.T) {
	if _, err := auth.LoadAssertionKeys(""); err != nil {
		t.Fatalf("no keys select the legacy exchange: %v", err)
	}
	if _, err := auth.LoadAssertionKeys("garbage"); err == nil {
		t.Fatal("invalid keys must fail")
	}
}
