// Package agent drives the OKD agent-based installer: it renders
// install-config.yaml and agent-config.yaml from the node model, pins
// openshift-install, oc and nmstatectl, builds the agent ISO and locks the
// cluster directory down. It also reads the rendezvous host's REST API and
// supervises wait-for, resetting a stalled node through the engine's callback.
package agent
