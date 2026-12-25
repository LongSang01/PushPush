package app

import (
	"pushpush/internal/cert"
	"pushpush/internal/config"
	"pushpush/internal/model"
	"pushpush/internal/security"
	"pushpush/internal/stats"
	"pushpush/internal/store"
)

type (
	Config        = config.Config
	Store         = store.Store
	AppSettings   = store.AppSettings
	Message       = model.Message
	APIKeyRecord  = model.APIKeyRecord
	DeviceRecord  = model.DeviceRecord
	DeviceGroup   = model.DeviceGroup
	StatsEngine   = stats.StatsEngine
	DeliveryRow   = stats.DeliveryRow
	OverviewStats = stats.OverviewStats
	CertInfo      = cert.CertInfo
	certReloader  = cert.CertReloader
	failLimiter   = security.FailLimiter
	ackItem       = model.AckItem
)

var (
	OpenStore         = store.OpenStore
	LoadConfig        = config.LoadConfig
	newCertReloader   = cert.NewCertReloader
	newFailLimiter    = security.NewFailLimiter
	normalizeBasePath = config.NormalizeBasePath
)

const (
	FlagArrived   = model.FlagArrived
	FlagDisplayed = model.FlagDisplayed
	FlagClicked   = model.FlagClicked
	FlagDismissed = model.FlagDismissed
)
