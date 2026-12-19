// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package labels

import (
	"errors"
	"slices"
	"strings"
)

const (
	SchemeHost       = "host"
	SchemeDocker     = "docker"
	SchemeKubernetes = "kubernetes"

	// SelfHostedPlatform is the platform marker act treats as "run on the host".
	SelfHostedPlatform = "-self-hosted"
)

type Label struct {
	Name   string
	Schema string
	Arg    string
	// Opaque marks a label whose name contains a colon but no supported schema,
	// like "pool:e57e18d4-...". It is kept verbatim and behaves like a host label.
	Opaque bool
}

func Parse(str string) (*Label, error) {
	if str == "" {
		return nil, errors.New("empty label")
	}

	name, remainder, hasSchema := strings.Cut(str, ":")
	label := &Label{Name: name, Schema: SchemeHost}
	if hasSchema {
		label.Schema, label.Arg, _ = strings.Cut(remainder, ":")
	}
	kubernetes := label.Schema == SchemeKubernetes && strings.HasPrefix(label.Arg, "//") && len(label.Arg) > 2
	if label.Schema != SchemeHost && label.Schema != SchemeDocker && !kubernetes {
		// Not a schema we know, or kubernetes without an image: the colon belongs to the label name itself.
		return &Label{
			Name:   str,
			Schema: SchemeHost,
			Opaque: true,
		}, nil
	}
	return label, nil
}

type Labels []*Label

func (l Labels) Equal(raw []string) bool {
	return slices.EqualFunc(l, raw, func(label *Label, value string) bool {
		parsed, err := Parse(value)
		return err == nil && *label == *parsed
	})
}

func (l Labels) RequireDocker() bool {
	return slices.ContainsFunc(l, func(label *Label) bool { return label.Schema == SchemeDocker })
}

func (l Labels) Lookup(name string) *Label {
	var folded *Label
	for _, label := range slices.Backward(l) {
		if label.Name == name {
			return label
		}
		if folded == nil && strings.EqualFold(name, label.Name) {
			folded = label
		}
	}
	return folded
}

func (l Labels) PickPlatform(runsOn []string) string {
	for _, exact := range []bool{true, false} {
		for _, name := range runsOn {
			label := l.Lookup(name)
			if label == nil || exact && label.Name != name {
				continue
			}
			switch label.Schema {
			case SchemeDocker:
				// "//" will be ignored
				return strings.TrimPrefix(label.Arg, "//")
			case SchemeKubernetes:
				return SchemeKubernetes + ":" + label.Arg
			case SchemeHost:
				return SelfHostedPlatform
			}
		}
	}
	return ""
}

func (l Labels) Names() []string {
	names := make([]string, 0, len(l))
	for _, label := range l {
		names = append(names, label.Name)
	}
	return names
}

func (l Labels) ToStrings() []string {
	ls := make([]string, 0, len(l))
	for _, label := range l {
		lbl := label.Name
		if !label.Opaque && label.Schema != "" {
			lbl += ":" + label.Schema
			if label.Arg != "" {
				lbl += ":" + label.Arg
			}
		}
		ls = append(ls, lbl)
	}
	return ls
}
