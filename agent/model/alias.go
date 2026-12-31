// Package model is a compatibility alias for
// github.com/flint-way/core/model, which was promoted out of the agent
// package so lower layers no longer import agent subpackages.
//
// Deprecated: import github.com/flint-way/core/model instead.
package model

import coremodel "github.com/flint-way/core/model"

type (
	CostLimits         = coremodel.CostLimits
	CostEvent          = coremodel.CostEvent
	CostTracker        = coremodel.CostTracker
	CostSnapshotForAPI = coremodel.CostSnapshotForAPI
	ModelPrice         = coremodel.ModelPrice
	PricingConfig      = coremodel.PricingConfig
	PatternPrice       = coremodel.PatternPrice
	Pricer             = coremodel.Pricer
	ModelHealth        = coremodel.ModelHealth
	FailoverEvent      = coremodel.FailoverEvent
	ModelRouter        = coremodel.ModelRouter
)

// DefaultPricing mirrors coremodel.DefaultPricing at init time. The map and
// slice inside are shared, but reassigning either variable does not update
// the other; assign to github.com/flint-way/core/model.DefaultPricing.
var DefaultPricing = coremodel.DefaultPricing

var (
	NewCostTracker     = coremodel.NewCostTracker
	NewPricer          = coremodel.NewPricer
	DefaultPricingPath = coremodel.DefaultPricingPath
	LoadPricing        = coremodel.LoadPricing
	NewModelRouter     = coremodel.NewModelRouter
)
