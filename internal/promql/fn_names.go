package promql

// PromQL function names the lowering refers to in more than one place.
const (
	// fnHoltWinters is the PromQL and plan IR name of holt_winters, to
	// which its double_exponential_smoothing alias is lowered.
	fnHoltWinters = "holt_winters"
	// fnPredictLinear is the PromQL and plan IR name of predict_linear.
	fnPredictLinear = "predict_linear"
	// fnQuantileOverTime is the PromQL and plan IR name of
	// quantile_over_time.
	fnQuantileOverTime = "quantile_over_time"
	// fnIntegral is the PromQL and plan IR name of integral.
	fnIntegral = "integral"
	// fnHistogramQuantile is the PromQL name of histogram_quantile.
	fnHistogramQuantile = "histogram_quantile"
	// fnInfo is the PromQL name of info.
	fnInfo = "info"
	// fnAbsent and fnAbsentOverTime are the PromQL names of absent and
	// absent_over_time.
	fnAbsent         = "absent"
	fnAbsentOverTime = "absent_over_time"
)

// integralWithStrategyArity is the argument count of
// `integral(v range-vector, strategy scalar)`, the form that names its
// quadrature strategy.
const integralWithStrategyArity = 2
