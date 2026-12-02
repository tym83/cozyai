package rating

import "github.com/tym83/cozyai/api/v1alpha1"

// AnnotationRateCardSeries selects a tenant's immutable price list series.
const AnnotationRateCardSeries = "ai.aenix.io/rate-card-series"

func SeriesOf(p *v1alpha1.UsagePolicy) string {
	if p != nil && p.Annotations[AnnotationRateCardSeries] != "" {
		return p.Annotations[AnnotationRateCardSeries]
	}
	return DefaultSeries
}
