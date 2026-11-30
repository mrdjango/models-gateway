package setting

import (
	"fmt"
	"sync"

	"github.com/QuantumNous/new-api/common"
)

// TensorGrid: per-model overrides for a pooled model (e.g. TensorGrid-Free),
// whose channels are many different upstream models. It needs a longer
// fallback chain and its own request cap without changing paid models.
//
//	ModelRetryTimes:             {"TensorGrid-Free": 12} replaces RetryTimes for that model
//	ModelRequestRateLimitModels: {"TensorGrid-Free": 5}  requests per user per minute
var (
	modelRetryTimes             = map[string]int{}
	modelRequestRateLimitModels = map[string]int{}
	modelLimitsMutex            sync.RWMutex
)

func parseModelIntMap(jsonStr string) (map[string]int, error) {
	m := map[string]int{}
	if jsonStr == "" {
		return m, nil
	}
	if err := common.Unmarshal([]byte(jsonStr), &m); err != nil {
		return nil, err
	}
	for name, v := range m {
		if v < 0 || v > 100 {
			return nil, fmt.Errorf("model %s: value %d must be between 0 and 100", name, v)
		}
	}
	return m, nil
}

func modelIntMapJSON(m map[string]int) string {
	modelLimitsMutex.RLock()
	defer modelLimitsMutex.RUnlock()
	b, _ := common.Marshal(m)
	return string(b)
}

func ModelRetryTimes2JSONString() string { return modelIntMapJSON(modelRetryTimes) }
func ModelRequestRateLimitModels2JSONString() string {
	return modelIntMapJSON(modelRequestRateLimitModels)
}

// CheckModelIntMap validates either option before it is saved.
func CheckModelIntMap(jsonStr string) error {
	_, err := parseModelIntMap(jsonStr)
	return err
}

func UpdateModelRetryTimesByJSONString(jsonStr string) error {
	m, err := parseModelIntMap(jsonStr)
	if err != nil {
		return err
	}
	modelLimitsMutex.Lock()
	modelRetryTimes = m
	modelLimitsMutex.Unlock()
	return nil
}

func UpdateModelRequestRateLimitModelsByJSONString(jsonStr string) error {
	m, err := parseModelIntMap(jsonStr)
	if err != nil {
		return err
	}
	modelLimitsMutex.Lock()
	modelRequestRateLimitModels = m
	modelLimitsMutex.Unlock()
	return nil
}

// RetryTimesForModel is the retry budget for one request of this model.
func RetryTimesForModel(model string) int {
	modelLimitsMutex.RLock()
	defer modelLimitsMutex.RUnlock()
	if n, ok := modelRetryTimes[model]; ok {
		return n
	}
	return common.RetryTimes
}

// ModelRequestRateLimit returns the per-user, per-minute request cap for the model; 0 = none.
func ModelRequestRateLimit(model string) int {
	modelLimitsMutex.RLock()
	defer modelLimitsMutex.RUnlock()
	return modelRequestRateLimitModels[model]
}

// IsPooledModel reports a model served by a pool of different upstream models
// (it has a ModelRetryTimes entry). Responses then name the pooled model, not
// whichever upstream model answered.
func IsPooledModel(model string) bool {
	modelLimitsMutex.RLock()
	defer modelLimitsMutex.RUnlock()
	_, ok := modelRetryTimes[model]
	return ok
}
