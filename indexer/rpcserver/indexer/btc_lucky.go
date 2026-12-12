package indexer

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/sat20-labs/satoshinet/indexer/common"
)

func (s *Handle) getBTCLuckyBlocks(c *gin.Context) {
	start, startErr := strconv.Atoi(c.DefaultQuery("start", "0"))
	limit, limitErr := strconv.Atoi(c.DefaultQuery("limit", "20"))
	if startErr != nil || limitErr != nil || start < 0 || limit < 1 || limit > 1000 {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "msg": "start must be nonnegative and limit must be between 1 and 1000"})
		return
	}
	if _, legacy := c.GetQuery("pubkey"); legacy {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "msg": "filter BTC lucky rewards by SatoshiNet address, not pubkey"})
		return
	}
	address := strings.TrimSpace(c.Query("address"))
	if address != "" {
		params := s.model.indexer.GetChainParam()
		script, err := common.BTCLuckyPaymentScript(address, params)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"code": -1, "msg": "invalid SatoshiNet receiving address"})
			return
		}
		address, err = common.BTCLuckyPaymentAddress(script, params)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"code": -1, "msg": "invalid SatoshiNet receiving address"})
			return
		}
	}
	result, err := s.model.indexer.GetBTCLuckyBlocks(address, start, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": -1, "msg": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "msg": "ok", "data": result})
}
