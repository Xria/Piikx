package config

import (
	"errors"

	serverconfig "github.com/TNTcraftHIM/Piik/internal/server/config"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

// PublicSTUNURLs requires explicit App public-link discovery destinations.
// Fewer than three disable the survey pair; no public service is selected by default.
func PublicSTUNURLs(override string) (stunURLs []string, prediction []string, err error) {
	stunURLs, err = serverconfig.ParseSTUNURLs(override, "PIIK_STUN_URLS")
	if err != nil {
		return nil, nil, err
	}
	if len(stunURLs) == 0 {
		return nil, nil, errors.New("PIIK_STUN_URLS is required for public invitations; configure your own STUN service")
	}
	if len(stunURLs) >= 3 {
		if len(stunURLs) > protocol.MaxIceServerURLs-protocol.MaxNatPredictionAuxiliaryStunURLs {
			return nil, nil, errors.New("PIIK_STUN_URLS must contain at most 6 URLs")
		}
		prediction = stunURLs[1:3]
	}
	return stunURLs, prediction, nil
}
