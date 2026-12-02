package meter

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"testing"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestClusterCredentialBinding(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = core.AddToScheme(scheme)
	key := []byte("01234567890123456789012345678901")
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("test-agent-token"))
	secret := &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credential", Namespace: "cozy-ai", Labels: map[string]string{"ai.aenix.io/meter-credential": "true"}}, Data: map[string][]byte{"cluster": []byte("cluster"), "tenant": []byte("tenant"), "tokenHMAC": []byte(hex.EncodeToString(mac.Sum(nil)))}}
	auth := KubeAuth{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build(), Namespace: "cozy-ai", HMACKey: key}
	for _, token := range []string{"test-agent-token", "wrong-token", ""} {
		r := httptest.NewRequest("POST", "/internal/meter/v1/intervals", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		p, err := auth.Authenticate(r)
		if token == "test-agent-token" {
			if err != nil || p.Cluster != "cluster" || p.Tenant != "tenant" || p.Billing || p.Internal {
				t.Fatal(p, err)
			}
		} else if err == nil {
			t.Fatal("invalid token accepted")
		}
	}
}
