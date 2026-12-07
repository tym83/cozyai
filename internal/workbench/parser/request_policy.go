package parser

import (
	"encoding/json"
	"errors"
	"strings"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

// KnowledgeUIDLabel identifies broker admission objects owned by a knowledge CR.
const KnowledgeUIDLabel = "ai.aenix.io/knowledge-uid"

// RequestAdmission restricts worker requests and protects controller-owned
// finalization/allocation state. Controller identity must come from an AppCluster
// SelfSubjectReview, not from tenant input or an unverified token payload.
func RequestAdmission(c Config, workerAccount, controllerIdentity string) (*admissionv1.ValidatingAdmissionPolicy, *admissionv1.ValidatingAdmissionPolicyBinding, error) {
	check := c
	check.Attempt = "00000000-0000-4000-8000-000000000000"
	check.Format = "md"
	check.InputSHA256 = strings.Repeat("0", 64)
	if _, err := Build(check); err != nil {
		return nil, nil, err
	}
	workerIdentity := "system:serviceaccount:" + c.Tenant + ":" + workerAccount
	if len(validation.IsDNS1123Subdomain(workerAccount)) != 0 || len(validation.IsValidLabelValue(c.KnowledgeUID)) != 0 || controllerIdentity == "" || controllerIdentity == "system:anonymous" || controllerIdentity == workerIdentity || len(controllerIdentity) > 1024 {
		return nil, nil, errors.New("invalid parser admission identity")
	}
	slots := AccessRequestNames(c.KnowledgeUID)
	name := requestAdmissionName(c.KnowledgeUID)
	metadata := metav1.ObjectMeta{Name: name, Labels: map[string]string{api.LabelManaged: labelTrue, api.LabelTenant: c.Tenant, KnowledgeUIDLabel: c.KnowledgeUID}}
	policy := &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metadata, Spec: admissionv1.ValidatingAdmissionPolicySpec{
		FailurePolicy:    new(admissionv1.Fail),
		MatchConstraints: &admissionv1.MatchResources{MatchPolicy: new(admissionv1.Equivalent), NamespaceSelector: &metav1.LabelSelector{}, ObjectSelector: &metav1.LabelSelector{}, ResourceRules: []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update, admissionv1.Delete}, Rule: admissionv1.Rule{APIGroups: []string{"coordination.k8s.io"}, APIVersions: []string{"v1"}, Resources: []string{"leases"}, Scope: new(admissionv1.NamespacedScope)}}}}},
		MatchConditions:  []admissionv1.MatchCondition{{Name: "parser-request-scope", Expression: "(request.namespace == " + celLiteral(c.Tenant) + " && request.name in " + celLiteral(slots) + ") || request.userInfo.username == " + celLiteral(workerIdentity)}},
		Variables: []admissionv1.Variable{
			{Name: "tenant", Expression: celLiteral(c.Tenant)},
			{Name: "worker", Expression: celLiteral(workerIdentity)},
			{Name: "broker", Expression: celLiteral(controllerIdentity)},
			{Name: "slots", Expression: celLiteral(slots)},
			{Name: "template", Expression: celLiteral(AccessTemplateDigest(c))},
		},
		Validations: requestValidations(),
	}}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: *metadata.DeepCopy(), Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: name, ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny}}}
	return policy, binding, nil
}

func celLiteral(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func requestValidations() []admissionv1.Validation {
	template := celLiteral(RequestTemplateAnnotation)
	namespaceUID := celLiteral(NamespaceUIDAnnotation)
	labels := celLiteral([]string{api.LabelManaged, api.LabelTenant, OwnerLabel, AttemptLabel})
	annotations := celLiteral([]string{RequestTemplateAnnotation, NamespaceUIDAnnotation})
	validations := []admissionv1.Validation{
		{Expression: "request.namespace == variables.tenant && request.name in variables.slots", Message: "parser requests require an assigned organization slot"},
		{Expression: "request.operation == 'DELETE' || (request.operation == 'CREATE' ? request.userInfo.username == variables.worker : request.userInfo.username == variables.broker)", Message: "parser request mutation is not authorized"},
		{Expression: "request.operation != 'CREATE' || (has(object.spec.holderIdentity) && object.spec.holderIdentity.matches('^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$') && has(object.spec.leaseDurationSeconds) && object.spec.leaseDurationSeconds == 600 && !has(object.spec.acquireTime) && !has(object.spec.renewTime) && !has(object.spec.leaseTransitions) && !has(object.spec.strategy) && !has(object.spec.preferredHolder) && (!has(object.metadata.finalizers) || size(object.metadata.finalizers) == 0) && has(object.metadata.annotations) && size(object.metadata.annotations) == 1 && object.metadata.annotations[" + template + "] == variables.template)", Message: "parser request template or lifetime is invalid"},
		{Expression: "request.operation != 'UPDATE' || (object.spec == oldObject.spec && object.metadata.labels == oldObject.metadata.labels && object.metadata.annotations[" + template + "] == oldObject.metadata.annotations[" + template + "])", Message: "parser request identity and template are immutable"},
		{Expression: "request.operation == 'DELETE' || ((!has(object.metadata.ownerReferences) || size(object.metadata.ownerReferences) == 0) && has(object.metadata.labels) && size(object.metadata.labels) == 4 && object.metadata.labels.all(k, k in " + labels + ") && object.metadata.labels[" + celLiteral(api.LabelManaged) + "] == 'true' && object.metadata.labels[" + celLiteral(api.LabelTenant) + "] == variables.tenant && object.metadata.labels[" + celLiteral(AttemptLabel) + "] == object.spec.holderIdentity && object.metadata.labels[" + celLiteral(OwnerLabel) + "].matches('^[0-9a-f]{32}$'))", Message: "parser request metadata is invalid"},
		{Expression: "request.operation == 'DELETE' || (has(object.metadata.annotations) && " + template + " in object.metadata.annotations && object.metadata.annotations.all(k, k in " + annotations + ") && (!(" + namespaceUID + " in object.metadata.annotations) || (size(object.metadata.annotations[" + namespaceUID + "]) > 0 && size(object.metadata.annotations[" + namespaceUID + "]) <= 128)) && (!has(object.metadata.finalizers) || (size(object.metadata.finalizers) <= 1 && object.metadata.finalizers.all(f, f == " + celLiteral(RequestFinalizer) + "))))", Message: "parser request allocation metadata is invalid"},
	}
	for i := range validations {
		validations[i].Reason = new(metav1.StatusReasonForbidden)
	}
	return validations
}

func requestAdmissionName(knowledgeUID string) string {
	return strings.TrimSuffix(AccessRequestNames(knowledgeUID)[0], "-0") + "-requests"
}
