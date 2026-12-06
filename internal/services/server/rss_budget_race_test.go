//go:build race

package server

// rssBudgetKiB is how much the server's memory may grow with fifty waiters
// parked. The race detector keeps shadow memory for every goroutine, so the
// same load grows a race build by 11 to 15 MiB where a normal build stays
// under 10.
const rssBudgetKiB = 20 * 1024
