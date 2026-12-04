/*
 *
 * Copyright 2026 gRPC authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

// Package credentials provides the credentials used for xDS-configured side
// channels (gRFC A102): buildable channel and call credentials paired with the
// identity of the configuration they were built from, and registries of
// credential parsers keyed by proto type URL.
package credentials

import (
	"bytes"
	"fmt"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/google"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/credentials/tls/certprovider"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	xdscredspb "github.com/envoyproxy/go-control-plane/envoy/extensions/grpc_service/channel_credentials/xds/v3"
)

const (
	insecureCredsTypeURL      = "type.googleapis.com/envoy.extensions.grpc_service.channel_credentials.insecure.v3.InsecureCredentials"
	googleDefaultCredsTypeURL = "type.googleapis.com/envoy.extensions.grpc_service.channel_credentials.google_default.v3.GoogleDefaultCredentials"
	xdsCredsTypeURL           = "type.googleapis.com/envoy.extensions.grpc_service.channel_credentials.xds.v3.XdsCredentials"
)

func init() {
	RegisterChannelCredsParser(insecureCredsTypeURL, func(config *anypb.Any, _ CertProviderConfigResolver) (*ChannelCreds, error) {
		return NewChannelCreds(protoIdentity(config), func() (credentials.Bundle, func(), error) { return insecure.NewBundle(), func() {}, nil }), nil
	})
	RegisterChannelCredsParser(googleDefaultCredsTypeURL, func(config *anypb.Any, _ CertProviderConfigResolver) (*ChannelCreds, error) {
		return NewChannelCreds(protoIdentity(config), func() (credentials.Bundle, func(), error) { return google.NewDefaultCredentials(), func() {}, nil }), nil
	})
	// Side channels use the configured fallback credentials.
	RegisterChannelCredsParser(xdsCredsTypeURL, func(config *anypb.Any, resolver CertProviderConfigResolver) (*ChannelCreds, error) {
		var cfg xdscredspb.XdsCredentials
		if err := anypb.UnmarshalTo(config, &cfg, proto.UnmarshalOptions{}); err != nil {
			return nil, fmt.Errorf("credentials: failed to unmarshal XdsCredentials: %v", err)
		}
		fallback := cfg.GetFallbackCredentials()
		if fallback == nil {
			return nil, fmt.Errorf("credentials: xds credentials missing required fallback credentials")
		}
		parser := GetChannelCredsParser(fallback.GetTypeUrl())
		if parser == nil {
			return nil, fmt.Errorf("credentials: unsupported fallback credentials type %q in xds credentials", fallback.GetTypeUrl())
		}
		parsed, err := parser(fallback, resolver)
		if err != nil {
			return nil, err
		}
		return NewChannelCreds(protoIdentity(config), parsed.Build), nil
	})
}

// CertProviderConfigResolver resolves certificate provider instance names to
// their configuration. It is implemented by the bootstrap config, and
// declared here so that credential parsers do not depend on the bootstrap
// package.
type CertProviderConfigResolver interface {
	CertProviderConfigs() map[string]*certprovider.BuildableConfig
}

// ChannelCredsParser validates a plugin and resolves bootstrap references.
// It must not acquire resources.
type ChannelCredsParser func(*anypb.Any, CertProviderConfigResolver) (*ChannelCreds, error)

// CallCredsParser validates a call credentials plugin without acquiring resources.
type CallCredsParser func(*anypb.Any) (*CallCreds, error)

var (
	// channelCredsParsers is a map from proto type URL to
	// ChannelCredsParser.
	channelCredsParsers = make(map[string]ChannelCredsParser)
	// callCredsParsers is a map from proto type URL to CallCredsParser.
	callCredsParsers = make(map[string]CallCredsParser)
)

// RegisterChannelCredsParser registers the parser for the given proto type
// URL. Must be called at init time. Not thread safe.
func RegisterChannelCredsParser(typeURL string, parser ChannelCredsParser) {
	channelCredsParsers[typeURL] = parser
}

// GetChannelCredsParser returns the parser registered for the given proto
// type URL, or nil if there is none.
func GetChannelCredsParser(typeURL string) ChannelCredsParser {
	return channelCredsParsers[typeURL]
}

// RegisterCallCredsParser registers the parser for the given proto type
// URL. Must be called at init time. Not thread safe.
func RegisterCallCredsParser(typeURL string, parser CallCredsParser) {
	callCredsParsers[typeURL] = parser
}

// GetCallCredsParser returns the parser registered for the given proto type
// URL, or nil if there is none.
func GetCallCredsParser(typeURL string) CallCredsParser {
	return callCredsParsers[typeURL]
}

// Identity identifies the configuration a credential was built from.
type Identity struct {
	// Type is the bootstrap credential type name for JSON-sourced
	// credentials, or the proto type URL for proto-sourced ones. The two
	// namespaces cannot collide: proto type URLs contain dots and slashes.
	Type string
	// Data is the raw JSON configuration, or the proto config value bytes.
	Data []byte
}

// Equal reports whether i and other describe the same configuration.
func (i Identity) Equal(other Identity) bool {
	return i.Type == other.Type && bytes.Equal(i.Data, other.Data)
}

// ChannelCreds is a validated channel credential configuration. It holds no
// resources and is safe for concurrent use.
type ChannelCreds struct {
	identity Identity
	build    func() (credentials.Bundle, func(), error)
}

func protoIdentity(config *anypb.Any) Identity {
	return Identity{Type: config.GetTypeUrl(), Data: config.GetValue()}
}

// NewChannelCreds creates a configuration whose Build calls build.
// build must be safe for concurrent use and follow the Build contract.
func NewChannelCreds(identity Identity, build func() (credentials.Bundle, func(), error)) *ChannelCreds {
	identity.Data = bytes.Clone(identity.Data)
	return &ChannelCreds{identity: identity, build: build}
}

// NewBorrowedChannelCreds wraps a bundle owned elsewhere, such as by bootstrap.
func NewBorrowedChannelCreds(bundle credentials.Bundle, identity Identity) *ChannelCreds {
	return NewChannelCreds(identity, func() (credentials.Bundle, func(), error) {
		return bundle, func() {}, nil
	})
}

// Build acquires credentials for one channel. On success the caller must
// invoke the non-nil release function exactly once, after closing the channel.
// Each build is released independently, including builds that share resources.
// On error Build releases any partial acquisitions itself.
func (c *ChannelCreds) Build() (credentials.Bundle, func(), error) { return c.build() }

// Identity returns the source configuration identity.
func (c *ChannelCreds) Identity() Identity {
	return Identity{Type: c.identity.Type, Data: bytes.Clone(c.identity.Data)}
}

// Equal compares credential configuration identities.
func (c *ChannelCreds) Equal(other *ChannelCreds) bool {
	if c == nil || other == nil {
		return c == other
	}
	return c.identity.Equal(other.identity)
}

// CallCreds is the call credential counterpart of ChannelCreds.
type CallCreds struct {
	identity Identity
	build    func() (credentials.PerRPCCredentials, func(), error)
}

// NewCallCreds creates a configuration whose Build calls build.
// build must be safe for concurrent use and follow the Build contract.
func NewCallCreds(identity Identity, build func() (credentials.PerRPCCredentials, func(), error)) *CallCreds {
	identity.Data = bytes.Clone(identity.Data)
	return &CallCreds{identity: identity, build: build}
}

// NewBorrowedCallCreds wraps call credentials owned elsewhere.
func NewBorrowedCallCreds(creds credentials.PerRPCCredentials, identity Identity) *CallCreds {
	return NewCallCreds(identity, func() (credentials.PerRPCCredentials, func(), error) {
		return creds, func() {}, nil
	})
}

// Build acquires call credentials for one channel. See ChannelCreds.Build
// for the release contract.
func (c *CallCreds) Build() (credentials.PerRPCCredentials, func(), error) { return c.build() }

// Identity returns the source configuration identity.
func (c *CallCreds) Identity() Identity {
	return Identity{Type: c.identity.Type, Data: bytes.Clone(c.identity.Data)}
}

// Equal compares credential configuration identities.
func (c *CallCreds) Equal(other *CallCreds) bool {
	if c == nil || other == nil {
		return c == other
	}
	return c.identity.Equal(other.identity)
}
