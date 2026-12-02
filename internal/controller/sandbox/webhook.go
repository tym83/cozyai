package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	sb "github.com/tym83/cozyai/internal/sandbox"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *Reconciler) ensureWebhook(ctx context.Context, c client.Client, p *api.SandboxPool) error {
	if r.Domain == "" || len(validation.IsDNS1123Subdomain(r.Domain)) != 0 {
		return fmt.Errorf("platform domain is required for the HTTPS sandbox admission webhook")
	}
	var secret corev1.Secret
	key := client.ObjectKey{Namespace: p.Namespace, Name: sb.WebhookSecret}
	if err := r.Get(ctx, key, &secret); apierrors.IsNotFound(err) {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		secret = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}, Data: map[string][]byte{"token": []byte(hex.EncodeToString(b))}}
		if err := r.Create(ctx, &secret); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	token := string(secret.Data["token"])
	if len(token) != 64 || strings.ContainsAny(token, "/?#") {
		return fmt.Errorf("invalid sandbox webhook credential")
	}
	webhook := &admissionv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "cozyai-sandbox-" + p.Namespace, Labels: map[string]string{api.LabelManaged: "true", api.LabelTenant: p.Namespace}}, Webhooks: []admissionv1.ValidatingWebhook{{
		Name: "sandbox.ai.aenix.io", AdmissionReviewVersions: []string{"v1"}, SideEffects: core.Ptr(admissionv1.SideEffectClassNoneOnDryRun), FailurePolicy: core.Ptr(admissionv1.Fail), TimeoutSeconds: core.Ptr[int32](10),
		ClientConfig:      admissionv1.WebhookClientConfig{URL: core.Ptr("https://ai." + r.Domain + "/internal/sandbox/admission/" + p.Namespace + "/" + token)},
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": p.Namespace}},
		ObjectSelector:    &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: sb.PoolUID, Operator: metav1.LabelSelectorOpExists}}},
		Rules:             []admissionv1.RuleWithOperations{{Operations: []admissionv1.OperationType{admissionv1.Create}, Rule: admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}, Scope: core.Ptr(admissionv1.NamespacedScope)}}},
	}}}
	return core.Apply(ctx, c, webhook)
}
