package agent

import "github.com/flint-way/core/agent/model"

type ModelPrice = model.ModelPrice
type PricingConfig = model.PricingConfig
type PatternPrice = model.PatternPrice
type Pricer = model.Pricer

var (
	DefaultPricing     = model.DefaultPricing
	NewPricer          = model.NewPricer
	DefaultPricingPath = model.DefaultPricingPath
	LoadPricing        = model.LoadPricing
)
