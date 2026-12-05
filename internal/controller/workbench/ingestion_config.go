package workbench

import (
	"encoding/json"
	"errors"
	"net/url"

	"k8s.io/apimachinery/pkg/util/validation"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workbench/worker"
)

// IngestionRuntime binds provider-approved source identities to a knowledge UID.
// Secret names refer exclusively to the organization's AppCluster namespace.
type IngestionRuntime struct {
	KnowledgeName         string            `json:"knowledgeName"`
	KnowledgeUID          string            `json:"knowledgeUID"`
	DatabaseSecret        string            `json:"databaseSecret"`
	GatewayTokenSecret    string            `json:"gatewayTokenSecret"`
	ParserImage           string            `json:"parserImage"`
	RuntimeClass          string            `json:"runtimeClass"`
	EncryptedStorageClass string            `json:"encryptedStorageClass"`
	Sources               []IngestionSource `json:"sources"`
}

// IngestionSource authorizes one exact CR source and its effective group probes.
type IngestionSource struct {
	Source                worker.Source `json:"source"`
	CredentialsSecretName string        `json:"credentialsSecretName"`
}

func ingestionConfig(k *api.AIKnowledgeBase, c KnowledgeRuntime) (worker.Config, error) {
	var out worker.Config
	var selected *IngestionRuntime
	for i := range c.Ingestion {
		candidate := &c.Ingestion[i]
		if candidate.KnowledgeName == k.Name && candidate.KnowledgeUID == string(k.UID) {
			if selected != nil {
				return out, errors.New("duplicate ingestion authorization")
			}
			selected = candidate
		}
	}
	if selected == nil {
		return out, errors.New("provider ingestion authorization is absent")
	}
	if len(validation.IsDNS1123Subdomain(selected.DatabaseSecret)) != 0 || len(validation.IsDNS1123Subdomain(selected.GatewayTokenSecret)) != 0 {
		return out, errors.New("ingestion Secret names are required")
	}
	out = worker.Config{ParserBroker: true, Tenant: k.Namespace, Namespace: k.Namespace, KnowledgeUID: string(k.UID), KnowledgeName: k.Name, AISystem: k.Spec.AISystem, Collection: knowledgeName(k), GatewayURL: c.GatewayURL, QdrantURL: c.QdrantURL, AuditURL: c.AuditURL, EmbeddingModel: k.Spec.EmbeddingModel, Dimensions: int(k.Spec.Dimensions), ChunkCharacters: int(k.Spec.ChunkCharacters), SyncSeconds: int(k.Spec.SyncSeconds), ParserImage: selected.ParserImage, RuntimeClass: selected.RuntimeClass, EncryptedStorageClass: selected.EncryptedStorageClass, Suspended: k.Spec.Suspended}
	if out.ChunkCharacters == 0 {
		out.ChunkCharacters = 1024
	}
	if out.SyncSeconds == 0 {
		out.SyncSeconds = 300
	}
	if len(selected.Sources) != len(k.Spec.Sources) {
		return out, errors.New("source authorization does not match declaration")
	}
	for _, declared := range k.Spec.Sources {
		source, err := approvedSource(declared, selected.Sources)
		if err != nil {
			return out, err
		}
		out.Sources = append(out.Sources, source)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return out, errors.New("invalid ingestion projection")
	}
	validated, err := worker.Decode(encoded)
	if err != nil {
		return out, errors.New("invalid ingestion projection")
	}
	return validated, nil
}

func approvedSource(declared api.KnowledgeSource, approved []IngestionSource) (worker.Source, error) {
	var found *IngestionSource
	for i := range approved {
		if approved[i].Source.Name == declared.Name {
			if found != nil {
				return worker.Source{}, errors.New("duplicate source authorization")
			}
			found = &approved[i]
		}
	}
	if found == nil || declared.Kind != found.Source.Kind || declared.CredentialsSecretName != found.CredentialsSecretName || len(validation.IsDNS1123Subdomain(found.CredentialsSecretName)) != 0 {
		return worker.Source{}, errors.New("source identity is not authorized")
	}
	location := url.URL{Scheme: "s3", Host: found.Source.Bucket, Path: "/" + found.Source.Prefix}
	expected := location.String()
	if found.Source.Kind == "confluence" {
		expected = found.Source.Endpoint + "/wiki/api/v2/spaces/" + found.Source.SpaceID
	}
	if found.Source.Kind == "sharepoint" {
		expected = found.Source.Endpoint + "/_api/web/lists(guid'" + found.Source.ListID + "')"
	}
	if declared.URI != expected {
		return worker.Source{}, errors.New("source location is not authorized")
	}
	return found.Source, nil
}
