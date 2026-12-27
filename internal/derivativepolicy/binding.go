package derivativepolicy

// BindingOrigin records why an immutable library policy binding exists. Schema
// 52 admits only the historical migration seed and audited first-library
// selection; media-validated activation and rollback are intentionally not
// representable until their dedicated runtime-authority migration.
type BindingOrigin string

const (
	BindingOriginMigration  BindingOrigin = "migration"
	BindingOriginInitial    BindingOrigin = "initial"
	BindingOriginActivation BindingOrigin = "activation"
)

// ActivationValidationState is deliberately closed for the schema-52
// foundation. An unvalidated binding is a selection fact, not a claim that a
// future media runtime has accepted it.
type ActivationValidationState string

const (
	ActivationValidationUnvalidated ActivationValidationState = "unvalidated"
	ActivationValidationValidated   ActivationValidationState = "validated"
)

// Binding is the internal durable current-or-historical identity of a library
// derivative-policy selection. It is not a browser projection.
type Binding struct {
	ID                        string
	LibraryID                 string
	Generation                int64
	PolicyID                  string
	PolicyDefinitionDigest    string
	Origin                    BindingOrigin
	ActivationValidationState ActivationValidationState
}
