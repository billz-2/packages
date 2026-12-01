// Package delivery is the root of a module for the reliable Kafka delivery of a service: package outbox
// sends the records written in the transaction of a business change, package inbox records the messages a
// consumer handled, package tasks runs the work after a message's commit, package shutdown stops the service
// in order, and cmd/migrations writes the tables' migration files. The packages import only the standard
// library, sarama, cloudevents (outbox/ce) and the Prometheus client (the *prom packages), so that a service
// gets no other dependency from them. See README.md for how a service plugs them in; example_test.go holds
// the whole wiring.
package delivery
