// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
)

// TransportOID names the certificate subject attribute that carries the transport of a plugin node: X.520 description. A standard attribute needs no registered OID, and the operator's subject settings cannot set it.
const TransportOID = "2.5.4.13"

var oidTransport = asn1.ObjectIdentifier{2, 5, 4, 13}

// ErrInvalidTransportAttribute means a certificate's subject names two different plugin transports.
var ErrInvalidTransportAttribute = errors.New("certificate names two different transports")

// TransportAttribute is the subject attribute a plugin's claim puts on a node's certificate: TransportAttribute("custom") -> {2.5.4.13 (description): "custom"}.
func TransportAttribute(transport string) pkix.AttributeTypeAndValue {
	return pkix.AttributeTypeAndValue{Type: oidTransport, Value: transport}
}

// TransportFromCertificate ignores a description that names no registered plugin, as that is the operator's own text ("light" -> ""), and refuses two different plugins with ErrInvalidTransportAttribute.
func TransportFromCertificate(cert *x509.Certificate) (string, error) {
	found := ""
	for _, name := range cert.Subject.Names {
		if !name.Type.Equal(oidTransport) {
			continue
		}
		value, _ := name.Value.(string)
		if !transport.IsPluginName(value) || !transport.IsRegistered(value) {
			continue
		}
		if found != "" && found != value {
			return "", ErrInvalidTransportAttribute
		}
		found = value
	}
	return found, nil
}
