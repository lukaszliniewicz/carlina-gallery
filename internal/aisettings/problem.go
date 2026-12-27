package aisettings

// Problem names what is wrong with a provider, in the words of the API. It never
// carries anything that the provider answered.
type Problem string

const (
	ProblemUnreachable        Problem = "provider_unreachable"
	ProblemCertificate        Problem = "provider_certificate"
	ProblemInsecureAddress    Problem = "provider_insecure_address"
	ProblemRejectedKey        Problem = "provider_rejected_key"
	ProblemModelNotFound      Problem = "provider_model_not_found"
	ProblemModelChanged       Problem = "provider_model_changed"
	ProblemNoImages           Problem = "provider_no_images"
	ProblemFailed             Problem = "provider_failed"
	ProblemCredentialRequired Problem = "credential_required"
)

func problemFor(code string) Problem {
	switch code {
	case "ok":
		return ""
	case "provider.unavailable", "provider.timeout":
		return ProblemUnreachable
	case "provider.certificate":
		return ProblemCertificate
	case "provider.insecure_address":
		return ProblemInsecureAddress
	case "provider.authentication":
		return ProblemRejectedKey
	case "provider.model_unavailable":
		return ProblemModelNotFound
	case "provider.attestation_mismatch":
		return ProblemModelChanged
	case "provider.capability_mismatch":
		return ProblemNoImages
	default:
		return ProblemFailed
	}
}
