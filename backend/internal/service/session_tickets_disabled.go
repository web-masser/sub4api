//go:build no_session_tickets

package service

// This distribution does not collect or replay upstream session tickets.
// Account authentication, routing and fingerprint scoring are independent.
const disableSessionTickets = true
