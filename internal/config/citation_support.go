package config

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/Victoroide/quarry-rag/internal/citationsupport"
)

func (c *Config) loadCitationSupport() error {
	c.CitationSupportTimeout = citationsupport.DefaultTimeout
	c.CitationSupportMaxPairs = citationsupport.DefaultMaxPairs
	if c.FakeMode {
		c.warnCitationSettingsNotUsed(offlineReason, true)
		return nil
	}
	c.CitationSupportModel = os.Getenv("CITATION_SUPPORT_MODEL")
	if c.CitationSupportModel == "" {
		c.warnCitationSettingsNotUsed("CITATION_SUPPORT_MODEL is empty, so no citation verifier runs", false)
		return nil
	}
	c.CitationSupportEndpoint = os.Getenv("CITATION_SUPPORT_ENDPOINT")
	c.CitationSupportToken = os.Getenv("CITATION_SUPPORT_TOKEN")
	c.CitationSupportCalibrationFile = os.Getenv("CITATION_SUPPORT_CALIBRATION_FILE")
	if err := citationsupport.ValidateSettings(c.CitationSupportModel, c.CitationSupportEndpoint, c.CitationSupportToken); err != nil {
		return detailError(err.Error(), fmt.Sprintf("config: %v", err), err)
	}
	var err error
	c.CitationSupportTimeout, err = envDurationOrDefault("CITATION_SUPPORT_TIMEOUT", citationsupport.DefaultTimeout)
	if err != nil {
		return err
	}
	if c.CitationSupportTimeout <= 0 || c.CitationSupportTimeout >= c.QueryTimeout {
		return ruleError("CITATION_SUPPORT_TIMEOUT must be positive and below QUERY_TIMEOUT")
	}
	c.CitationSupportMaxPairs, err = envIntOrDefault("CITATION_SUPPORT_MAX_PAIRS", citationsupport.DefaultMaxPairs)
	if err != nil {
		return err
	}
	if c.CitationSupportMaxPairs < 1 || c.CitationSupportMaxPairs > citationsupport.MaxPairs {
		return ruleError("CITATION_SUPPORT_MAX_PAIRS must be in [1, %d]", citationsupport.MaxPairs)
	}
	return nil
}

// warnCitationSettingsNotUsed reports the citation verifier settings that are
// set while no verifier runs, so that a malformed one cannot hide. A value equal
// to the default, as in .env.example, says nothing and is not reported. The
// model itself is named only when offline mode ignores it.
func (c *Config) warnCitationSettingsNotUsed(why string, includeModel bool) {
	keys := []string{"CITATION_SUPPORT_ENDPOINT", "CITATION_SUPPORT_TOKEN", "CITATION_SUPPORT_CALIBRATION_FILE", "CITATION_SUPPORT_TIMEOUT", "CITATION_SUPPORT_MAX_PAIRS"}
	if includeModel {
		keys = append([]string{"CITATION_SUPPORT_MODEL"}, keys...)
	}
	for _, key := range keys {
		if value := os.Getenv(key); value != "" && !isCitationDefault(key, value) {
			c.warnSetting(key, stateNotUsed, why)
		}
	}
}

func isCitationDefault(key, value string) bool {
	switch key {
	case "CITATION_SUPPORT_TIMEOUT":
		timeout, err := time.ParseDuration(value)
		return err == nil && timeout == citationsupport.DefaultTimeout
	case "CITATION_SUPPORT_MAX_PAIRS":
		pairs, err := strconv.Atoi(value)
		return err == nil && pairs == citationsupport.DefaultMaxPairs
	}
	return false
}
