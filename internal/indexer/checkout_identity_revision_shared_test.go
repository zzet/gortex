package indexer

import "github.com/zzet/gortex/internal/config"

// cohortCoordinatorConfig is what a coordinator the lifecycle built looks like:
// a frozen index configuration plus the named configuration domains. A
// coordinator missing the sections is refused by the producer, which is the
// refusal TestRefusedCheckoutCohortIsNotReusable drives on purpose.
func cohortCoordinatorConfig() CheckoutCoordinatorConfig {
	return CheckoutCoordinatorConfig{
		ConfigSections: dedicatedBaseConfigSections(config.Default()),
	}
}
