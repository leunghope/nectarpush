package me

// Chinese messages this module puts on the wire. They are copied verbatim from
// apps/api/src/modules/me/me.service.ts and auth.service.ts so the parity
// harness compares byte-identical bodies.

const (
	msgUserNotFound  = "用户不存在"
	msgDuplicateName = "用户名已存在"
	msgEmailTaken    = "该邮箱已被其他账号使用"

	msgEmailCodeRequired = "请填写邮箱验证码"
	msgOldPasswordWrong  = "旧密码不正确"
	msgInvalidCode       = "验证码无效或已过期"

	msgEmailRequired          = "请输入邮箱地址"
	msgEmailUnchanged         = "邮箱未变化，无需验证"
	msgSMTPNotReadyForChange  = "SMTP 未配置，暂时无法发送验证码；邮箱可保存，但无法用于找回密码"
	msgVerificationCodeSent   = "验证码已发送"
	msgSMTPNotConfigured      = "邮件服务未配置"
	mailSubjectChangeEmail    = "蜂鸟推送邮箱变更验证码"
	mailBodyChangeEmailFormat = "你的验证码是 %s，10 分钟内有效。"

	msgOAuthNotBound    = "当前未绑定该第三方账号"
	msgSetPasswordFirst = "请先设置登录密码后再解绑"
	msgOAuthUnbound     = "已解绑第三方账号"

	msgRootCannotDelete = "root 用户不能注销，请先转移所有权"
	msgAccountDeleted   = "账号已注销"

	// msgDeletedDisplayNamePrefix is prefixed with the user id on soft delete
	// (`已注销用户${id}` in me.service.ts deleteAccount).
	msgDeletedDisplayNamePrefix = "已注销用户"

	msgInvalidChannelPrefix = "无效的渠道名称："
)

// MessageAccountDeleted is exported for the handler layer, which builds the
// DELETE /api/me envelope after the cookie has been cleared.
const MessageAccountDeleted = msgAccountDeleted

// MessageOAuthUnbound is exported for the handler layer (the response carries
// only a message key, no data).
const MessageOAuthUnbound = msgOAuthUnbound
