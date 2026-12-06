// Package acpworker is the worker program for agents that speak the Agent
// Client Protocol (ACP) over stdio: it hosts one agent's conversation in a
// sandbox and answers the worker contract (docs/lead-and-workers.md, "The
// worker contract") that the controller drives for every worker agent.
//
// What is particular to an agent is data: a Profile says how to start its ACP
// server and how to turn its approvals off. The conversation, the events and
// control files, the status receipt, the ask_lead and update_progress tools,
// and the link to the controller are the same for all of them. It is a leaf of
// the services, like the egress proxy: it imports only the contract.
package acpworker
