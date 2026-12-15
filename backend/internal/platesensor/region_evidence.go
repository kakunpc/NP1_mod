package platesensor

// regionEvidenceMargin is the summed log-likelihood lead a region needs over
// its runner-up before it may fill a region the field votes left blank.
const regionEvidenceMargin = 13.7

func addRegionEvidence(sum *map[string]float64, frame map[string]float64) {
	if len(frame) == 0 {
		return
	}
	if *sum == nil {
		*sum = map[string]float64{}
	}
	for region, excess := range frame {
		(*sum)[region] += excess
	}
}

// summedRegion returns the region whose summed evidence leads every other
// candidate by regionEvidenceMargin. Unlisted candidates count as zero.
func summedRegion(sum map[string]float64) string {
	best, first, second := "", 0.0, 0.0
	for region, total := range sum {
		if total > first {
			best, first, second = region, total, first
		} else if total > second {
			second = total
		}
	}
	if first-second < regionEvidenceMargin {
		return ""
	}
	return best
}
