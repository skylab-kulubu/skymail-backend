// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb pkg/validator/validator.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

// Package validator is the struct validator the configuration and, later, the
// request bodies use (go-playground/validator, field names from the json tag).
package validator

import (
	"reflect"
	"strings"

	"github.com/go-playground/validator/v10"
)

type StructValidator interface {
	Validate(out any) error
}

type structValidator struct {
	validate *validator.Validate
}

// ValidationErrors is what Validate returns for a struct that breaks a rule.
type ValidationErrors = validator.ValidationErrors

func NewStructValidator() StructValidator {
	vld := validator.New()
	vld.RegisterTagNameFunc(func(fld reflect.StructField) string {
		name := strings.SplitN(fld.Tag.Get("json"), ",", 2)[0]
		if name == "-" {
			return ""
		}
		return name
	})
	return &structValidator{validate: vld}
}

func (v *structValidator) Validate(out any) error {
	return v.validate.Struct(out)
}
