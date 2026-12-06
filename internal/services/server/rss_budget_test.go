//go:build !race

package server

// rssBudgetKiB is how much the server's memory may grow with fifty waiters
// parked.
const rssBudgetKiB = 10 * 1024
