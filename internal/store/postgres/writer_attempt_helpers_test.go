package postgres

import "github.com/Victoroide/quarry-rag/internal/domain"

var testWriterTarget = domain.ExternalWriterTarget{Provider: domain.ExternalWriterProviderPinecone, Namespace: "fixture"}

// writerTestReply models an attempt the sender could or could not settle in
// process: a rejection proves no effect, an unconfirmed attempt proves nothing.
func writerTestReply(settled bool) domain.ExternalWriterReply {
	if settled {
		return domain.ExternalWriterReply{Outcome: domain.ExternalWriterRejected}
	}
	return domain.ExternalWriterReply{Outcome: domain.ExternalWriterUnconfirmed}
}
