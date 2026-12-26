// Package opcua provides an OPC UA server that exposes PLC tag data
// to SCADA/HMI clients using gopcua/opcua.
//
// The server creates one namespace per PLC and maps each tag to an
// OPC UA variable node. Tag values are updated from the PLC Manager's
// in-memory tag store.
//
// Security modes (None, Sign, SignAndEncrypt) and anonymous access are
// configurable via lgb.yaml. Username logins, checked against the gateway's
// users, are accepted on SignAndEncrypt only. gopcua enforces the security of
// the channel; sessions and identities are the session gate's (gate.go).
package opcua
