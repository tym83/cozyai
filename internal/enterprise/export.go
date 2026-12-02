package enterprise

import (
	"encoding/csv"
	"encoding/json"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"io"
	"strings"
)

// EURecord maps inventory to Annex VIII registration fields. Missing entries
// remain explicit; export does not assert that a registration is complete.
type EURecord struct {
	ID                      string   `json:"systemIdentification"`
	Role                    string   `json:"registrationRole"`
	ProviderName            string   `json:"providerName"`
	ProviderAddress         string   `json:"providerAddress"`
	Contact                 string   `json:"contactDetails"`
	TradeName               string   `json:"tradeName"`
	IntendedPurpose         string   `json:"intendedPurpose"`
	Description             string   `json:"inputsAndOperatingLogic"`
	AnnexIII                string   `json:"annexIIICategory"`
	Status                  string   `json:"systemStatus"`
	MemberStates            []string `json:"memberStates"`
	Certificate             string   `json:"certificate"`
	DeclarationOfConformity string   `json:"declarationOfConformity"`
	InstructionsForUse      string   `json:"instructionsForUse"`
	Deployer                string   `json:"deployerName"`
	FRIA                    string   `json:"fundamentalRightsImpactAssessment"`
}

func EUExport(w io.Writer, systems []api.AISystem) error {
	records := []EURecord{}
	for _, s := range systems {
		r := s.Spec.Registration
		records = append(records, EURecord{ID: s.Namespace + "/" + s.Name, Role: s.Spec.Role, ProviderName: r.ProviderName, ProviderAddress: r.ProviderAddress, Contact: r.Contact, TradeName: r.TradeName, IntendedPurpose: s.Spec.Purpose, Description: r.Description, AnnexIII: s.Spec.AnnexIII, Status: r.Status, MemberStates: r.MemberStates, Certificate: r.Certificate, DeclarationOfConformity: r.DeclarationOfConformity, InstructionsForUse: r.InstructionsForUse, Deployer: s.Spec.Owner, FRIA: s.Spec.FRIA})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(records)
}

// csvCell prevents spreadsheet formulas in human-entered registry fields.
func csvCell(s string) string {
	if strings.ContainsAny(strings.TrimLeft(s, " \t\r\n")[:min(1, len(strings.TrimLeft(s, " \t\r\n")))], "=+-@") || strings.HasPrefix(s, "\t") || strings.HasPrefix(s, "\r") {
		return "'" + s
	}
	return s
}
func BankCSV(w io.Writer, systems []api.AISystem) error {
	out := csv.NewWriter(w)
	if err := out.Write([]string{"tenant", "ai_system", "owner", "purpose", "role", "risk_class", "annex_iii", "fria", "content_logging", "models", "sources", "lineage", "callers", "evaluations"}); err != nil {
		return err
	}
	for _, s := range systems {
		values := map[string][]string{}
		for _, r := range s.Status.Relationships {
			values[r.Relation] = append(values[r.Relation], r.Target)
		}
		row := []string{s.Namespace, s.Name, s.Spec.Owner, s.Spec.Purpose, s.Spec.Role, s.Spec.RiskClass, s.Spec.AnnexIII, s.Spec.FRIA, s.Spec.ContentLogging, strings.Join(values["model"], ";"), strings.Join(values["source"], ";"), strings.Join(values["lineage"], ";"), strings.Join(values["caller"], ";"), strings.Join(s.Status.Evaluations, ";")}
		for i := range row {
			row[i] = csvCell(row[i])
		}
		if err := out.Write(row); err != nil {
			return err
		}
	}
	out.Flush()
	return out.Error()
}
