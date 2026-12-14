package model

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"gorm.io/gorm"
)

// MergeTokenConsumption transfers the source key's current and cumulative
// consumption to the target key. Configured quotas are unchanged; the target's
// remaining quota is reduced by the source's current-period usage. The source
// key is disabled and its current/cumulative usage is cleared so the same
// consumption is not counted twice.
func MergeTokenConsumption(userID, sourceID, targetID int) error {
	if userID <= 0 || sourceID <= 0 || targetID <= 0 || sourceID == targetID {
		return errors.New("invalid token merge parameters")
	}

	tx := DB.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	var tokens []Token
	if err := lockForUpdate(tx).
		Where("user_id = ? AND id IN ?", userID, []int{sourceID, targetID}).
		Find(&tokens).Error; err != nil {
		tx.Rollback()
		return err
	}
	if len(tokens) != 2 {
		tx.Rollback()
		return gorm.ErrRecordNotFound
	}

	var source, target *Token
	for i := range tokens {
		switch tokens[i].Id {
		case sourceID:
			source = &tokens[i]
		case targetID:
			target = &tokens[i]
		}
	}
	if source == nil || target == nil {
		tx.Rollback()
		return gorm.ErrRecordNotFound
	}
	if source.TotalUsedQuota < 0 || target.TotalUsedQuota < 0 ||
		source.TotalUsedQuota > math.MaxInt64-target.TotalUsedQuota {
		tx.Rollback()
		return errors.New("token consumption exceeds supported limit")
	}
	if source.UsedQuota < 0 || target.UsedQuota < 0 || source.RemainQuota < 0 || target.RemainQuota < 0 {
		tx.Rollback()
		return errors.New("token quota contains an invalid negative value")
	}
	maxInt := int(^uint(0) >> 1)
	if source.UsedQuota > maxInt-target.UsedQuota {
		tx.Rollback()
		return errors.New("token usage exceeds supported limit")
	}
	if !target.UnlimitedQuota && source.UsedQuota > target.RemainQuota {
		tx.Rollback()
		return errors.New("target token quota is insufficient for merged usage")
	}

	mergedTotal := target.TotalUsedQuota + source.TotalUsedQuota
	mergedUsed := target.UsedQuota + source.UsedQuota
	targetUpdates := map[string]interface{}{
		"total_used_quota": mergedTotal,
		"used_quota":       mergedUsed,
	}
	if !target.UnlimitedQuota {
		targetUpdates["remain_quota"] = target.RemainQuota - source.UsedQuota
	}
	if err := tx.Model(&Token{}).Where("id = ? AND user_id = ?", targetID, userID).
		Updates(targetUpdates).Error; err != nil {
		tx.Rollback()
		return err
	}
	sourceUpdates := map[string]interface{}{
		"total_used_quota": int64(0),
		"used_quota":       0,
		"status":           common.TokenStatusDisabled,
	}
	if !source.UnlimitedQuota {
		sourceUpdates["remain_quota"] = source.Quota
	}
	if err := tx.Model(&Token{}).Where("id = ? AND user_id = ?", sourceID, userID).
		Updates(sourceUpdates).Error; err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit().Error; err != nil {
		return err
	}

	if common.RedisEnabled {
		if err := invalidateTokenCacheForMutation(source.Key); err != nil {
			common.SysLog("failed to clear source token cache after merge: " + err.Error())
		}
		if err := invalidateTokenCacheForMutation(target.Key); err != nil {
			common.SysLog("failed to clear target token cache after merge: " + err.Error())
		}
	}
	return nil
}

type TokenQuotaAllocation struct {
	TokenID int
	Quota   int64
}

// AllocateTokenQuota records missing key usage on selected finite keys.
// The user's wallet and configured key quotas are unchanged; each allocation
// increases key usage and decreases the same key's remaining quota.
func AllocateTokenQuota(userID int, allocations []TokenQuotaAllocation) error {
	if userID <= 0 || len(allocations) == 0 {
		return errors.New("invalid token quota allocation parameters")
	}

	requested := make(map[int]int64, len(allocations))
	for _, allocation := range allocations {
		if allocation.TokenID <= 0 || allocation.Quota <= 0 {
			return errors.New("token allocation must be positive")
		}
		if _, exists := requested[allocation.TokenID]; exists {
			return errors.New("duplicate token allocation")
		}
		requested[allocation.TokenID] = allocation.Quota
	}

	tx := DB.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	var user User
	if err := lockForUpdate(tx).Where("id = ?", userID).First(&user).Error; err != nil {
		tx.Rollback()
		return err
	}
	var tokens []Token
	if err := lockForUpdate(tx).Where("user_id = ?", userID).Find(&tokens).Error; err != nil {
		tx.Rollback()
		return err
	}
	byID := make(map[int]*Token, len(tokens))
	var keyUsed int64
	for i := range tokens {
		token := &tokens[i]
		if token.UsedQuota < 0 || token.RemainQuota < 0 || token.Quota < 0 || token.TotalUsedQuota < 0 {
			tx.Rollback()
			return errors.New("token quota contains an invalid negative value")
		}
		if int64(token.UsedQuota) > math.MaxInt64-keyUsed {
			tx.Rollback()
			return errors.New("key usage exceeds supported limit")
		}
		keyUsed += int64(token.UsedQuota)
		if !token.UnlimitedQuota {
			if _, requestedToken := requested[token.Id]; !requestedToken {
				continue
			}
			byID[token.Id] = token
		}
	}
	if len(byID) != len(requested) {
		tx.Rollback()
		return gorm.ErrRecordNotFound
	}
	if user.Quota < 0 || user.UsedQuota < 0 || int64(user.Quota) > math.MaxInt64-int64(user.UsedQuota) {
		tx.Rollback()
		return errors.New("user quota contains an invalid value")
	}
	// User.UsedQuota includes usage from keys that may no longer exist. The
	// positive difference is the portion that can be recorded on existing keys.
	available := int64(user.UsedQuota) - keyUsed
	if available <= 0 {
		tx.Rollback()
		return errors.New("no positive quota difference to allocate")
	}
	var allocationTotal int64
	for _, delta := range requested {
		if delta > math.MaxInt64-allocationTotal {
			tx.Rollback()
			return errors.New("token allocation exceeds supported limit")
		}
		allocationTotal += delta
	}
	if allocationTotal > available {
		tx.Rollback()
		return errors.New("allocation cannot exceed the quota difference")
	}
	maxInt := int64(^uint(0) >> 1)
	for tokenID, delta := range requested {
		token := byID[tokenID]
		if delta > int64(token.RemainQuota) || delta > maxInt-int64(token.UsedQuota) || delta > math.MaxInt64-token.TotalUsedQuota {
			tx.Rollback()
			return errors.New("token remaining quota is insufficient for allocation")
		}
		if err := tx.Model(&Token{}).Where("id = ? AND user_id = ?", tokenID, userID).Updates(map[string]interface{}{
			"used_quota":       token.UsedQuota + int(delta),
			"remain_quota":     token.RemainQuota - int(delta),
			"total_used_quota": token.TotalUsedQuota + delta,
		}).Error; err != nil {
			tx.Rollback()
			return err
		}
	}
	if err := tx.Commit().Error; err != nil {
		return err
	}
	if common.RedisEnabled {
		for tokenID := range requested {
			if err := invalidateTokenCacheForMutation(byID[tokenID].Key); err != nil {
				common.SysLog("failed to clear token cache after quota allocation: " + err.Error())
			}
		}
	}
	return nil
}

type Token struct {
	Id                 int            `json:"id"`
	UserId             int            `json:"user_id" gorm:"index"`
	Key                string         `json:"key" gorm:"type:varchar(128);uniqueIndex"`
	Status             int            `json:"status" gorm:"default:1"`
	Name               string         `json:"name" gorm:"index" `
	CreatedTime        int64          `json:"created_time" gorm:"bigint"`
	AccessedTime       int64          `json:"accessed_time" gorm:"bigint"`
	ExpiredTime        int64          `json:"expired_time" gorm:"bigint;default:-1"` // -1 means never expired
	RemainQuota        int            `json:"remain_quota" gorm:"default:0"`
	Quota              int            `json:"quota" gorm:"default:0"` // configured quota restored by reset
	SortOrder          int64          `json:"-" gorm:"index"`
	UnlimitedQuota     bool           `json:"unlimited_quota"`
	ModelLimitsEnabled bool           `json:"model_limits_enabled"`
	ModelLimits        string         `json:"model_limits" gorm:"type:text"`
	AllowIps           *string        `json:"allow_ips" gorm:"default:''"`
	UsedQuota          int            `json:"used_quota" gorm:"default:0"` // used quota
	TotalUsedQuota     int64          `json:"total_used_quota" gorm:"bigint;default:0"`
	Group              string         `json:"group" gorm:"default:''"`
	CrossGroupRetry    bool           `json:"cross_group_retry"` // 跨分组重试，仅auto分组有效
	AutoGroups         string         `json:"-" gorm:"type:text"`
	DeletedAt          gorm.DeletedAt `gorm:"index"`
	// 允许用此令牌查询所属用户的额度；新建令牌默认开启，已有令牌升级后保持关闭
	AllowUserQuotaQuery bool   `json:"allow_user_quota_query"`
	CacheExpiresAt      int64  `json:"-" gorm:"-"`
	CacheMAC            string `json:"-" gorm:"-"`
}

func (token *Token) GetAutoGroups() ([]string, error) {
	if token.AutoGroups == "" {
		return nil, nil
	}
	var groups []string
	if err := common.UnmarshalJsonStr(token.AutoGroups, &groups); err != nil {
		return nil, err
	}
	return groups, nil
}

func (token *Token) SetAutoGroups(groups []string) error {
	if len(groups) == 0 {
		token.AutoGroups = ""
		return nil
	}
	data, err := common.Marshal(groups)
	if err != nil {
		return err
	}
	token.AutoGroups = string(data)
	return nil
}

func (token *Token) Clean() {
	token.Key = ""
}

func MaskTokenKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 4 {
		return strings.Repeat("*", len(key))
	}
	if len(key) <= 8 {
		return key[:2] + "****" + key[len(key)-2:]
	}
	return key[:4] + "**********" + key[len(key)-4:]
}

func (token *Token) GetFullKey() string {
	return token.Key
}

func (token *Token) GetMaskedKey() string {
	return MaskTokenKey(token.Key)
}

func (token *Token) GetIpLimits() []string {
	// delete empty spaces
	//split with \n
	ipLimits := make([]string, 0)
	if token.AllowIps == nil {
		return ipLimits
	}
	cleanIps := strings.ReplaceAll(*token.AllowIps, " ", "")
	if cleanIps == "" {
		return ipLimits
	}
	ips := strings.SplitSeq(cleanIps, "\n")
	for ip := range ips {
		ip = strings.TrimSpace(ip)
		ip = strings.ReplaceAll(ip, ",", "")
		if ip != "" {
			ipLimits = append(ipLimits, ip)
		}
	}
	return ipLimits
}

func GetAllUserTokens(userId int, startIdx int, num int) ([]*Token, error) {
	var tokens []*Token
	var err error
	err = DB.Where("user_id = ?", userId).Order("sort_order asc, id desc").Limit(num).Offset(startIdx).Find(&tokens).Error
	return tokens, err
}

// sanitizeLikePattern 校验并清洗用户输入的 LIKE 搜索模式。
// 规则：
//  1. 转义 ! 和 _（使用 ! 作为 ESCAPE 字符，兼容 MySQL/PostgreSQL/SQLite）
//  2. 连续的 % 合并为单个 %
//  3. 最多允许 2 个 %
//  4. 含 % 时（模糊搜索），去掉 % 后关键词长度必须 >= 2
//  5. 不含 % 时按精确匹配
func sanitizeLikePattern(input string) (string, error) {
	// 1. 先转义 ESCAPE 字符 ! 自身，再转义 _
	//    使用 ! 而非 \ 作为 ESCAPE 字符，避免 MySQL 中反斜杠的字符串转义问题
	input = strings.ReplaceAll(input, "!", "!!")
	input = strings.ReplaceAll(input, `_`, `!_`)

	if err := validateLikePattern(input); err != nil {
		return "", err
	}

	// 5. 无 % 时，精确全匹配
	return input, nil
}

func validateLikePattern(input string) error {
	// 1. 连续的 % 直接拒绝
	if strings.Contains(input, "%%") {
		return common.NewMessage("The search pattern cannot contain consecutive % wildcards")
	}

	// 2. 统计 % 数量，不得超过 2
	count := strings.Count(input, "%")
	if count > 2 {
		return common.NewMessage("The search pattern can contain at most 2 % wildcards")
	}

	// 3. 含 % 时，去掉 % 后关键词长度必须 >= 2
	if count > 0 {
		stripped := strings.ReplaceAll(input, "%", "")
		if len(stripped) < 2 {
			return common.NewMessage("Fuzzy search keywords must be at least 2 characters long")
		}
	}

	return nil
}

const searchHardLimit = 100

func SearchUserTokens(userId int, keyword string, token string, offset int, limit int) (tokens []*Token, total int64, err error) {
	// model 层强制截断
	if limit <= 0 || limit > searchHardLimit {
		limit = searchHardLimit
	}
	if offset < 0 {
		offset = 0
	}

	if token != "" {
		token = strings.TrimPrefix(token, "sk-")
	}

	// 超量用户（令牌数超过上限）只允许精确搜索，禁止模糊搜索
	maxTokens := operation_setting.GetMaxUserTokens()
	hasFuzzy := strings.Contains(keyword, "%") || strings.Contains(token, "%")
	if hasFuzzy {
		count, err := CountUserTokens(userId)
		if err != nil {
			common.SysLog(common.LogText("failed to count user tokens: %s", err.Error()))
			return nil, 0, common.NewMessage("Failed to get the token count")
		}
		if int(count) > maxTokens {
			return nil, 0, common.NewMessage("Token count exceeds the limit. Only exact search is allowed, do not use the % wildcard")
		}
	}

	baseQuery := DB.Model(&Token{}).Where("user_id = ?", userId)

	// 非空才加 LIKE 条件，空则跳过（不过滤该字段）
	if keyword != "" {
		keywordPattern, err := sanitizeLikePattern(keyword)
		if err != nil {
			return nil, 0, err
		}
		baseQuery = baseQuery.Where("name LIKE ? ESCAPE '!'", keywordPattern)
	}
	if token != "" {
		tokenPattern, err := sanitizeLikePattern(token)
		if err != nil {
			return nil, 0, err
		}
		baseQuery = baseQuery.Where(commonKeyCol+" LIKE ? ESCAPE '!'", tokenPattern)
	}

	// 先查匹配总数（用于分页，受 maxTokens 上限保护，避免全表 COUNT）
	err = baseQuery.Limit(maxTokens).Count(&total).Error
	if err != nil {
		common.SysError(common.LogText("failed to count search tokens: %s", err.Error()))
		return nil, 0, common.NewMessage("Failed to search tokens")
	}

	// 再分页查数据
	err = baseQuery.Order("sort_order asc, id desc").Offset(offset).Limit(limit).Find(&tokens).Error
	if err != nil {
		common.SysError(common.LogText("failed to search tokens: %s", err.Error()))
		return nil, 0, common.NewMessage("Failed to search tokens")
	}
	return tokens, total, nil
}

func ValidateUserToken(key string) (token *Token, err error) {
	if key == "" {
		return nil, ErrTokenNotProvided
	}
	token, err = GetTokenByKey(key, false)
	if err == nil {
		if token.Status == common.TokenStatusExhausted ||
			token.Status == common.TokenStatusExpired ||
			token.Status != common.TokenStatusEnabled {
			return token, ErrTokenInvalid
		}
		if token.ExpiredTime != -1 && token.ExpiredTime < common.GetTimestamp() {
			if !common.RedisEnabled {
				token.Status = common.TokenStatusExpired
				err := token.SelectUpdate()
				if err != nil {
					common.SysLog(common.LogText("failed to update token status%s", err.Error()))
				}
			}
			return token, ErrTokenInvalid
		}
		if !token.UnlimitedQuota && token.RemainQuota <= 0 {
			if !common.RedisEnabled {
				token.Status = common.TokenStatusExhausted
				err := token.SelectUpdate()
				if err != nil {
					common.SysLog(common.LogText("failed to update token status%s", err.Error()))
				}
			}
			return token, ErrTokenInvalid
		}
		return token, nil
	}
	common.SysLog(common.LogText("ValidateUserToken: failed to get token: %s", err.Error()))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrTokenInvalid
	}
	return nil, fmt.Errorf("%w: %v", ErrDatabase, err)
}

func GetTokenByIds(id int, userId int) (*Token, error) {
	if id == 0 || userId == 0 {
		return nil, common.NewMessage("Token ID or user ID is empty")
	}
	token := Token{Id: id, UserId: userId}
	var err error = nil
	err = DB.First(&token, "id = ? and user_id = ?", id, userId).Error
	return &token, err
}

func GetTokenById(id int) (*Token, error) {
	if id == 0 {
		return nil, errors.New("token id is empty")
	}
	token := Token{Id: id}
	var err error = nil
	err = DB.First(&token, "id = ?", id).Error
	return &token, err
}

func GetTokenByKey(key string, fromDB bool) (token *Token, err error) {
	if !fromDB && common.RedisEnabled {
		// Try Redis first
		token, err := cacheGetTokenByKey(key)
		if err == nil {
			return token, nil
		}
		// Don't return error - fall through to DB
	}
	token = &Token{}
	if err = DB.Where(commonKeyCol+" = ?", key).First(token).Error; err != nil {
		return nil, err
	}
	if common.RedisEnabled {
		// 用数据库快照初始化或修复元数据，Lua 保留正在使用的额度计数。
		// 初始化失败不影响本次读取。
		if _, cacheErr := cacheInitToken(*token); cacheErr != nil {
			common.SysLog(common.LogText("failed to init token cache: %s", cacheErr.Error()))
		}
	}
	return token, nil
}

func (token *Token) Insert() error {
	if token.SortOrder == 0 {
		var maxSortOrder int64
		if err := DB.Model(&Token{}).
			Where("user_id = ?", token.UserId).
			Select("COALESCE(MAX(sort_order), -1)").
			Scan(&maxSortOrder).Error; err != nil {
			return err
		}
		token.SortOrder = maxSortOrder + 1
	}
	var err error
	err = DB.Create(token).Error
	return err
}

// Update Make sure your token's fields is completed, because this will update non-zero values
func (token *Token) Update() (err error) {
	// 写库前失效缓存并设置 fence，防止并发读者把过期快照重新写回缓存。
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog(common.LogText("failed to invalidate token cache before update: %s", cacheErr.Error()))
	}
	return DB.Model(token).Select("name", "status", "expired_time", "remain_quota", "quota", "unlimited_quota",
		"model_limits_enabled", "model_limits", "allow_ips", "group", "cross_group_retry", "auto_groups",
		"allow_user_quota_query").Updates(token).Error
}

// ReorderToken moves one token before or after another token in the user's
// complete list, then normalizes sort_order so pagination and filtering remain
// stable.
func ReorderToken(id int, targetID int, userID int, before bool) error {
	if id == 0 || targetID == 0 || userID == 0 {
		return errors.New("id、targetID 或 userID 为空！")
	}
	if id == targetID {
		return nil
	}

	tx := DB.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	var tokens []Token
	if err := lockForUpdate(tx).
		Where("user_id = ?", userID).
		Order("sort_order asc, id desc").
		Find(&tokens).Error; err != nil {
		tx.Rollback()
		return err
	}

	fromIndex, targetIndex := -1, -1
	for i := range tokens {
		switch tokens[i].Id {
		case id:
			fromIndex = i
		case targetID:
			targetIndex = i
		}
	}
	if fromIndex < 0 || targetIndex < 0 {
		tx.Rollback()
		return gorm.ErrRecordNotFound
	}

	moved := tokens[fromIndex]
	tokens = append(tokens[:fromIndex], tokens[fromIndex+1:]...)
	if fromIndex < targetIndex {
		targetIndex--
	}
	insertAt := targetIndex
	if !before {
		insertAt++
	}
	if insertAt < 0 {
		insertAt = 0
	}
	if insertAt > len(tokens) {
		insertAt = len(tokens)
	}
	tokens = append(tokens, Token{})
	copy(tokens[insertAt+1:], tokens[insertAt:])
	tokens[insertAt] = moved

	for i := range tokens {
		if err := tx.Model(&Token{}).
			Where("id = ? AND user_id = ?", tokens[i].Id, userID).
			Update("sort_order", int64(i)).Error; err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit().Error
}

func (token *Token) SelectUpdate() (err error) {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog(common.LogText("failed to invalidate token cache before status update: %s", cacheErr.Error()))
	}
	// This can update zero values
	return DB.Model(token).Select("accessed_time", "status").Updates(token).Error
}

func (token *Token) Delete() (err error) {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog(common.LogText("failed to invalidate token cache before delete: %s", cacheErr.Error()))
	}
	return DB.Delete(token).Error
}

func (token *Token) IsModelLimitsEnabled() bool {
	return token.ModelLimitsEnabled
}

func (token *Token) GetModelLimits() []string {
	if token.ModelLimits == "" {
		return []string{}
	}
	return strings.Split(token.ModelLimits, ",")
}

func (token *Token) GetModelLimitsMap() map[string]bool {
	limits := token.GetModelLimits()
	limitsMap := make(map[string]bool)
	for _, limit := range limits {
		limitsMap[limit] = true
	}
	return limitsMap
}

func DisableModelLimits(tokenId int) error {
	token, err := GetTokenById(tokenId)
	if err != nil {
		return err
	}
	token.ModelLimitsEnabled = false
	token.ModelLimits = ""
	return token.Update()
}

func DeleteTokenById(id int, userId int) (err error) {
	// Why we need userId here? In case user want to delete other's token.
	if id == 0 || userId == 0 {
		return common.NewMessage("Token ID or user ID is empty")
	}
	token := Token{Id: id, UserId: userId}
	err = DB.Where(token).First(&token).Error
	if err != nil {
		return err
	}
	return token.Delete()
}

func IncreaseTokenQuota(tokenId int, key string, quota int) (err error) {
	if quota < 0 {
		return errors.New("quota cannot be negative")
	}
	if common.RedisEnabled {
		gopool.Go(func() {
			// 守卫式增量：哈希不存在时跳过，由下次读取从数据库水合，
			// 绝不创建只有配额字段的残缺哈希。
			if _, err := cacheApplyTokenQuotaDelta(tokenId, key, int64(quota)); err != nil {
				common.SysLog(common.LogText("failed to increase token quota: %s", err.Error()))
			}
		})
	}
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeTokenQuota, tokenId, quota)
		return nil
	}
	return increaseTokenQuota(tokenId, quota)
}

func increaseTokenQuota(id int, quota int) (err error) {
	err = DB.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]any{
			"remain_quota":     gorm.Expr("remain_quota + ?", quota),
			"used_quota":       gorm.Expr("used_quota - ?", quota),
			"total_used_quota": gorm.Expr("CASE WHEN total_used_quota < ? THEN 0 ELSE total_used_quota - ? END", quota, quota),
			"accessed_time":    common.GetTimestamp(),
		},
	).Error
	return err
}

func DecreaseTokenQuota(id int, key string, quota int) (err error) {
	if quota < 0 {
		return errors.New("quota cannot be negative")
	}
	if common.RedisEnabled {
		gopool.Go(func() {
			if _, err := cacheApplyTokenQuotaDelta(id, key, int64(-quota)); err != nil {
				common.SysLog(common.LogText("failed to decrease token quota: %s", err.Error()))
			}
		})
	}
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeTokenQuota, id, -quota)
		return nil
	}
	return decreaseTokenQuota(id, quota)
}

func decreaseTokenQuota(id int, quota int) (err error) {
	err = DB.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]any{
			"remain_quota":     gorm.Expr("remain_quota - ?", quota),
			"used_quota":       gorm.Expr("used_quota + ?", quota),
			"total_used_quota": gorm.Expr("total_used_quota + ?", quota),
			"accessed_time":    common.GetTimestamp(),
		},
	).Error
	return err
}

func BatchResetTokenQuota(ids []int, userId int) (int, error) {
	if len(ids) == 0 || userId == 0 {
		return 0, errors.New("ids 或 userId 为空！")
	}
	if common.BatchUpdateEnabled {
		batchUpdateRunLock.Lock()
		defer batchUpdateRunLock.Unlock()
		batchUpdateLocks[BatchUpdateTypeTokenQuota].Lock()
		pending := make(map[int]int, len(ids))
		for _, id := range ids {
			if value := batchUpdateStores[BatchUpdateTypeTokenQuota][id]; value != 0 {
				pending[id] = value
				delete(batchUpdateStores[BatchUpdateTypeTokenQuota], id)
			}
		}
		batchUpdateLocks[BatchUpdateTypeTokenQuota].Unlock()
		for id, value := range pending {
			if err := increaseTokenQuota(id, value); err != nil {
				return 0, err
			}
		}
	}
	tx := DB.Begin()
	if tx.Error != nil {
		return 0, tx.Error
	}
	var tokens []Token
	if err := lockForUpdate(tx).Where("user_id = ? AND id IN ?", userId, ids).Find(&tokens).Error; err != nil {
		tx.Rollback()
		return 0, err
	}
	resetCount := 0
	for i := range tokens {
		if tokens[i].UnlimitedQuota {
			continue
		}
		tokens[i].RemainQuota = tokens[i].Quota
		tokens[i].UsedQuota = 0
		if tokens[i].Status == common.TokenStatusExhausted {
			tokens[i].Status = common.TokenStatusEnabled
		}
		if err := tx.Model(&tokens[i]).Select("remain_quota", "used_quota", "status").Updates(&tokens[i]).Error; err != nil {
			tx.Rollback()
			return 0, err
		}
		resetCount++
	}
	if err := tx.Commit().Error; err != nil {
		return 0, err
	}
	if common.RedisEnabled {
		for _, token := range tokens {
			if !token.UnlimitedQuota {
				if err := invalidateTokenCacheForMutation(token.Key); err != nil {
					common.SysLog("failed to clear token cache after batch quota reset: " + err.Error())
				}
			}
		}
	}
	return resetCount, nil
}

// CountUserTokens returns total number of tokens for the given user, used for pagination
func CountUserTokens(userId int) (int64, error) {
	var total int64
	err := DB.Model(&Token{}).Where("user_id = ?", userId).Count(&total).Error
	return total, err
}

// BatchDeleteTokens 删除指定用户的一组令牌，返回成功删除数量
func BatchDeleteTokens(ids []int, userId int) (int, error) {
	if len(ids) == 0 {
		return 0, common.NewMessage("Token IDs cannot be empty")
	}

	tx := DB.Begin()

	var tokens []Token
	if err := tx.Where("user_id = ? AND id IN (?)", userId, ids).Find(&tokens).Error; err != nil {
		tx.Rollback()
		return 0, err
	}
	if err := invalidateTokensCache(tokens); err != nil {
		common.SysLog(common.LogText("failed to invalidate token cache before batch delete: %s", err.Error()))
	}

	if err := tx.Where("user_id = ? AND id IN (?)", userId, ids).Delete(&Token{}).Error; err != nil {
		tx.Rollback()
		return 0, err
	}

	if err := tx.Commit().Error; err != nil {
		return 0, err
	}

	return len(tokens), nil
}

func BatchUpdateTokenGroup(ids []int, userId int, group string) (int, error) {
	if len(ids) == 0 {
		return 0, errors.New("ids 不能为空！")
	}

	tx := DB.Begin()
	if tx.Error != nil {
		return 0, tx.Error
	}

	var tokens []Token
	if err := tx.Select("id", commonKeyCol).
		Where("user_id = ? AND id IN (?)", userId, ids).
		Find(&tokens).Error; err != nil {
		tx.Rollback()
		return 0, err
	}

	updates := map[string]interface{}{"group": group}
	if group != "auto" {
		updates["cross_group_retry"] = false
	}
	if err := tx.Model(&Token{}).
		Where("user_id = ? AND id IN (?)", userId, ids).
		Updates(updates).Error; err != nil {
		tx.Rollback()
		return 0, err
	}

	if err := tx.Commit().Error; err != nil {
		return 0, err
	}

	if common.RedisEnabled {
		gopool.Go(func() {
			if err := invalidateTokensCache(tokens); err != nil {
				common.SysLog("failed to invalidate token cache after batch group update: " + err.Error())
			}
		})
	}

	return len(tokens), nil
}

func GetTokenKeysByIds(ids []int, userId int) ([]Token, error) {
	var tokens []Token
	err := DB.Select("id", commonKeyCol).
		Where("user_id = ? AND id IN (?)", userId, ids).
		Find(&tokens).Error
	return tokens, err
}

// InvalidateUserTokensCache 清理指定用户所有令牌在 Redis 中的缓存，
// 配合 InvalidateUserCache 使用，可在用户被禁用/删除时立即阻断其令牌的请求。
// 下一次请求将从数据库重新加载令牌及用户状态，从而立即识别出被禁用的用户。
func InvalidateUserTokensCache(userId int) error {
	if !common.RedisEnabled {
		return nil
	}
	if userId <= 0 {
		return errors.New("invalid user id")
	}
	var tokens []Token
	if err := DB.Unscoped().
		Select("id", commonKeyCol).
		Where("user_id = ?", userId).
		Find(&tokens).Error; err != nil {
		return err
	}
	return invalidateTokensCache(tokens)
}

func invalidateTokensCache(tokens []Token) error {
	if !common.RedisEnabled {
		return nil
	}
	var firstErr error
	for _, t := range tokens {
		if t.Key == "" {
			continue
		}
		if err := invalidateTokenCacheForMutation(t.Key); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
