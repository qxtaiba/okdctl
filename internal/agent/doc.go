// Package agent drives the OKD agent-based installer: it renders
// install-config.yaml, agent-config.yaml and the day-2 nodes-config.yaml from
// the node model, pins openshift-install, oc and nmstatectl, builds the agent
// ISO and the node-image join ISO and locks the cluster directory down. It
// also reads the rendezvous host's REST API and supervises wait-for, resetting
// a stalled node through the engine's callback.
package agent
