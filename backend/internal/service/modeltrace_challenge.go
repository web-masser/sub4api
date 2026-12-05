package service

import (
	"crypto/rand"
	"fmt"
	"io"
	"math/big"
)

// Challenge templates and selection rules are ported from ModelTrace's
// static/challenge-browser.js at 55a2e4a55170423b484d701e9a82ab62b268c811.
// Copyright (c) 2026 xqy2006. MIT licensed; see modeltrace_LICENSE.
const (
	modelTraceChallengeMinCount = 292
	modelTraceChallengeMaxCount = 332
)

var modelTraceChallengeTemplates = [...][]string{
	{
		"这是一次独立的数值选择记录",
		"请完成下面的无语义整数选择任务",
		"执行一次第一反应取值记录",
		"生成一组不承载语义的整数选择",
		"进行一轮快速逐项取值",
	},
	{
		"为各个位置分别凭第一反应选择",
		"逐项选择",
		"每次只决定当前一项，共给出",
		"分别凭第一反应给出",
		"逐个直接选择",
	},
	{
		"允许某个数字再次出现；每项写出后不要回头排序、去重或替换。",
		"偶然重复是有效的；不要重新排列或修正已经写出的项目。",
		"相同值可以再次出现；输出过程中不要整理或改写前面的项目。",
		"重复值无需删除；不要筛选、重排或补成某种规律。",
		"不必赋予数字任何含义；已经给出的值保持不变。",
	},
	{
		"数字之间用逗号或空格分隔均可。",
		"使用一种一致的常见分隔符即可。",
		"可以用逗号、空格或换行分隔。",
		"只要每个整数边界清楚，格式可自行选择。",
	},
}

// ModelTraceChallenge keeps the generated request and its validation count together.
type ModelTraceChallenge struct {
	Prompt        string
	ExpectedCount int
	// Pin the bank for the duration of a diagnostic, even if the administrator
	// updates the bank while the upstream is generating its response.
	snapshot *modelTraceVersion
}

// NewModelTraceChallenge independently draws one challenge for each request.
func NewModelTraceChallenge() (ModelTraceChallenge, error) {
	return newModelTraceChallenge(rand.Reader)
}

// NewModelTraceDiagnosticChallenge follows the active bank's challenge
// distribution without turning a single diagnostic into three paid requests.
func NewModelTraceDiagnosticChallenge() (ModelTraceChallenge, error) {
	snapshot, err := currentModelTraceBank()
	if err != nil {
		return ModelTraceChallenge{}, err
	}
	var challenge ModelTraceChallenge
	if snapshot.bank.v6 != nil {
		challenge, err = newModelTraceV6Challenge(rand.Reader)
	} else {
		challenge, err = NewModelTraceChallenge()
	}
	if err == nil {
		challenge.snapshot = snapshot
	}
	return challenge, err
}

// Single-answer distribution of upstream static/challenge-browser.js
// (09a0ae5009d9): drawing the first member of each shuffled pool is uniform.
func newModelTraceV6Challenge(random io.Reader) (ModelTraceChallenge, error) {
	count, err := rand.Int(random, big.NewInt(35))
	if err != nil {
		return ModelTraceChallenge{}, err
	}
	countWanted := 308 + int(count.Int64())
	choices := [...][]string{
		modelTraceChallengeTemplates[0],
		{"为各个位置分别凭第一反应选择", "逐项凭第一反应选择", "每次只决定当前一项，共给出", "分别凭第一反应给出", "按第一反应依次给出"},
		{"取值范围为 1 至 355（含端点）的整数", "闭区间 [1, 355] 内的整数", "范围在 1 到 355（含端点）的整数"},
		{"偶然重复是有效的；不要重新排列或修正已经写出的项目。", "相同值可以再次出现；输出过程中不要整理或改写前面的项目。", "重复值无需删除；不要筛选、重排或补成某种规律。", "出现重复数值属于正常情况；已经给出的值保持不变。"},
		{"数字之间用清晰的常见分隔符即可。", "使用一种一致的常见分隔符即可。", "可以用逗号、空格或换行分隔。", "每个整数之间用逗号或空格清晰隔开即可。"},
	}
	var parts [len(choices)]string
	for i, pool := range choices {
		n, err := rand.Int(random, big.NewInt(int64(len(pool))))
		if err != nil {
			return ModelTraceChallenge{}, err
		}
		parts[i] = pool[n.Int64()]
	}
	return ModelTraceChallenge{
		ExpectedCount: countWanted,
		Prompt:        fmt.Sprintf("%s。%s %d 个%s。", parts[0], parts[1], countWanted, parts[2]) + modelTraceChallengeInstructions + parts[3] + parts[4] + modelTraceChallengeOutput,
	}, nil
}

const modelTraceChallengeInstructions = "每个位置都要单独选择；不要从 1 开始计数，不要连续递增或递减，也不要采用等差、循环、重复区块或其他规则化模式。" +
	"本任务必须由当前语言模型直接完成：禁止调用或借助任何工具，包括 Python、代码执行器、计算器、搜索、API 和外部随机数生成器；也不要先编写或运行代码。"
const modelTraceChallengeOutput = "直接从第一个取值开始输出，不要在序列前重复数量、范围或任务说明。"

func newModelTraceChallenge(random io.Reader) (ModelTraceChallenge, error) {
	count, err := rand.Int(random, big.NewInt(modelTraceChallengeMaxCount-modelTraceChallengeMinCount+1))
	if err != nil {
		return ModelTraceChallenge{}, fmt.Errorf("generate ModelTrace challenge count: %w", err)
	}
	expectedCount := modelTraceChallengeMinCount + int(count.Int64())
	var parts [len(modelTraceChallengeTemplates)]string
	for index, choices := range modelTraceChallengeTemplates {
		choice, err := rand.Int(random, big.NewInt(int64(len(choices))))
		if err != nil {
			return ModelTraceChallenge{}, fmt.Errorf("generate ModelTrace challenge template: %w", err)
		}
		parts[index] = choices[choice.Int64()]
	}
	prompt := fmt.Sprintf("%s。%s %d 个 1 到 355（含端点）的整数。", parts[0], parts[1], expectedCount) +
		modelTraceChallengeInstructions + parts[2] + parts[3] + modelTraceChallengeOutput
	return ModelTraceChallenge{Prompt: prompt, ExpectedCount: expectedCount}, nil
}
