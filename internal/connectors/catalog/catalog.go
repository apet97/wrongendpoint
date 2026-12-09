// Package catalog assembles the same permitted driver implementations for API and worker roles.
package catalog

import (
	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/connectors/brokers"
	"github.com/apet97/wrongendpoint/internal/connectors/chat"
	"github.com/apet97/wrongendpoint/internal/connectors/mail"
	"github.com/apet97/wrongendpoint/internal/connectors/storage"
	"github.com/jackc/pgx/v5/pgconn"
)

func Drivers(databaseConfig func() pgconn.Config) []connectors.Driver {
	return []connectors.Driver{
		connectors.HTTPAction(), connectors.PostgresAction(databaseConfig),
		brokers.Kafka(), brokers.NATS(), brokers.MQTT(), brokers.AMQP(),
		storage.S3(), mail.SMTP(),
		chat.Slack(), chat.Pumble(), chat.Teams(), chat.Discord(),
	}
}
