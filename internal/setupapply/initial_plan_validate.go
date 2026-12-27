package setupapply

// validateInitialPlan proves the complete sealed generation-zero authority
// without reading the host. Platform adapters may then add their own protected
// filesystem/process checks.
func validateInitialPlan(plan InitialPlan) error {
	if _, err := canonicalTargets(plan.Authority, installationAuthorityPath); err != nil {
		return ErrInvalidInput
	}
	return nil
}
