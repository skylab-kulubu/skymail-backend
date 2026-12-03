// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/config/config.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

// Package config reads SkyMail's settings: the environment, over a .env in the
// working directory when there is one (README, "Ortam değişkenleri").
package config

import (
	"errors"
	"reflect"
	"strings"

	"github.com/skylab-kulubu/skymail-backend/pkg/validator"
	"github.com/spf13/viper"
)

// DefaultKeycloakClientID is the client SkyMail's roles are on (skymail:use,
// skymail:manage, skymail:read) when KEYCLOAK_CLIENT_ID does not say.
const DefaultKeycloakClientID = "skymail"

// DefaultAppPort is the port SkyMail listens on when APP_PORT does not say.
const DefaultAppPort = 3000

// Graph modes (SKYMAIL_GRAPH): the in-memory fake Graph the sandbox and the
// tests run against, or Microsoft Graph with the info@ mailbox (production
// only; SPEC §3.5). There is no default, so a production task never runs on
// the fake because a variable was left out.
const (
	GraphFake = "fake"
	GraphReal = "graph"
)

type Config struct {
	DatabaseURL      string `mapstructure:"DATABASE_URL" validate:"required"`
	KeycloakRealmURL string `mapstructure:"KEYCLOAK_REALM_URL" validate:"required,url"`
	KeycloakClientID string `mapstructure:"KEYCLOAK_CLIENT_ID"`
	Graph            string `mapstructure:"SKYMAIL_GRAPH" validate:"required,oneof=fake graph"`
	AppPort          int    `mapstructure:"APP_PORT" validate:"gte=0,lte=65535"`
}

// LoadConfig reads and validates Config.
func LoadConfig(vld validator.StructValidator) (config Config, err error) {
	if err = LoadEnv(); err != nil {
		return config, err
	}
	// Unmarshal sees a variable only once it is bound, when there is no .env.
	bindEnvs(reflect.TypeOf(config))
	if err = viper.Unmarshal(&config); err != nil {
		return config, err
	}
	config.Graph = strings.TrimSpace(config.Graph)
	config.KeycloakRealmURL = strings.TrimRight(strings.TrimSpace(config.KeycloakRealmURL), "/")
	if err = vld.Validate(&config); err != nil {
		return config, err
	}
	if config.KeycloakClientID == "" {
		config.KeycloakClientID = DefaultKeycloakClientID
	}
	if config.AppPort == 0 {
		config.AppPort = DefaultAppPort
	}
	return config, nil
}

// LoadEnv sets up the source Value reads: the environment, over a .env in the
// working directory when there is one.
func LoadEnv() error {
	viper.AddConfigPath(".")
	viper.SetConfigName(".env")
	viper.SetConfigType("env")
	if err := viper.ReadInConfig(); err != nil {
		var notFound viper.ConfigFileNotFoundError
		if !errors.As(err, &notFound) {
			return err
		}
	}
	viper.AutomaticEnv()
	return nil
}

func bindEnvs(t reflect.Type) {
	for i := 0; i < t.NumField(); i++ {
		if tag, ok := t.Field(i).Tag.Lookup("mapstructure"); ok {
			_ = viper.BindEnv(tag)
		}
	}
}

// Value is a setting outside Config, read from the same source.
func Value(key string) string {
	return viper.GetString(key)
}
