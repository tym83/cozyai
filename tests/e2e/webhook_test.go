//go:build e2e

package e2e

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
)

//go:embed jobs/webhook.py
var webhookScript string

type webhookObservation struct {
	Attempts       int      `json:"attempts"`
	ValidSignature bool     `json:"validSignature"`
	BodyHashes     []string `json:"bodyHashes"`
	Statuses       []string `json:"statuses"`
}

func webhookReceiver(t *testing.T, tenant string) (string, func() map[string]webhookObservation) {
	t.Helper()
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.WithTimeout(context.Background(), 60*time.Second)
	defer c()
	root, err := k.CoreV1().Secrets("cozy-ai").Get(ctx, "cozyai-serverless", metav1.GetOptions{})
	if err != nil {
		t.Fatal("webhook signing root unavailable")
	}
	mac := hmac.New(sha256.New, root.Data["COZYAI_WEBHOOK_SECRET"])
	_, _ = mac.Write([]byte(tenant))
	signing := hex.EncodeToString(mac.Sum(nil))
	var random [32]byte
	if _, err = rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	token := hex.EncodeToString(random[:])
	name := fmt.Sprintf("e2e-webhook-%d", time.Now().UnixNano())
	ns := "tenant-aiprov"
	path := "/e2e/webhook/" + name
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		_ = k.NetworkingV1().Ingresses(ns).Delete(ctx, name, metav1.DeleteOptions{})
		_ = k.CoreV1().Services(ns).Delete(ctx, name, metav1.DeleteOptions{})
		_ = k.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{})
		_ = k.CoreV1().Secrets(ns).Delete(ctx, name, metav1.DeleteOptions{})
		_ = k.CoreV1().ConfigMaps(ns).Delete(ctx, name, metav1.DeleteOptions{})
	})
	_, err = k.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, StringData: map[string]string{"SIGNING_KEY": signing, "EVIDENCE_TOKEN": token}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal("receiver credentials creation failed")
	}
	_, err = k.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: map[string]string{"receiver.py": webhookScript}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	no := false
	deadline := int64(1200)
	labels := map[string]string{"ai.aenix.io/e2e-webhook": name}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Spec: corev1.PodSpec{AutomountServiceAccountToken: &no, ActiveDeadlineSeconds: &deadline, RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "receiver", Image: "python:3.12-slim", Command: []string{"python", "/probe/receiver.py"}, EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}}, VolumeMounts: []corev1.VolumeMount{{Name: "script", MountPath: "/probe", ReadOnly: true}}, ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)}}}, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")}}}}, Volumes: []corev1.Volume{{Name: "script", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}}}}}
	if _, err = k.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err = k.CoreV1().Services(ns).Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.ServiceSpec{Selector: labels, Ports: []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(8080)}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	class := "tenant-root"
	prefix := networkingv1.PathTypePrefix
	ingress := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: networkingv1.IngressSpec{IngressClassName: &class, Rules: []networkingv1.IngressRule{{Host: "ai.workshop.aenix.io", IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{Path: path, PathType: &prefix, Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: name, Port: networkingv1.ServiceBackendPort{Number: 8080}}}}}}}}}}}
	if _, err = k.NetworkingV1().Ingresses(ns).Create(ctx, ingress, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	evidence := func() map[string]webhookObservation {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		code, raw, err := tenantRequest(ctx, tenant, token, "GET", path+"/evidence", nil)
		if err != nil || code != 200 {
			return nil
		}
		var v map[string]webhookObservation
		if json.Unmarshal(raw, &v) != nil {
			return nil
		}
		return v
	}
	poll(t, "public webhook receiver positive control", 2*time.Minute, func() bool { return evidence() != nil })
	return publicBase + path, evidence
}

func webhookRetry(t *testing.T, r *result) {
	f := serverlessFixture(t, "tenant-aicust1", "2.4.1", false, 0, 1)
	url, observe := webhookReceiver(t, f.tenant)
	id := f.submit(t, map[string]any{"echo": "signed-webhook"}, map[string]any{"webhook": url})
	f.state(t, id, "COMPLETED", 3*time.Minute)
	var v webhookObservation
	poll(t, "webhook retry delivery", 2*time.Minute, func() bool { v = observe()[id]; return v.Attempts >= 2 })
	r.Measured["webhook"] = v
	if !v.ValidSignature || len(v.BodyHashes) < 2 || v.BodyHashes[0] != v.BodyHashes[1] {
		t.Error("webhook signature or retry body changed")
	}
	for _, state := range v.Statuses {
		if state != "COMPLETED" {
			t.Error("webhook terminal status mismatch")
		}
	}
	db := usageDB(t)
	var delivered string
	poll(t, "delivery acknowledgement", time.Minute, func() bool {
		return db.QueryRow(context.Background(), "SELECT webhook_state FROM serverless_jobs WHERE tenant=$1 AND endpoint_id=$2 AND id=$3", f.tenant, f.id, id).Scan(&delivered) == nil && delivered == "delivered"
	})
}
func init() { drivers["B7"] = webhookRetry }
