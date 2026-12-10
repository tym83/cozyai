//go:build e2e

package e2e

import "testing"

func TestA1_ModelSupplyChain(t *testing.T)      { runScenario(t, "A1") }
func TestA2_OpenAICompatibility(t *testing.T)   { runScenario(t, "A2") }
func TestA3_SingleActivation(t *testing.T)      { runScenario(t, "A3") }
func TestA4_StreamDrain(t *testing.T)           { runScenario(t, "A4") }
func TestA5_KeyRevocation(t *testing.T)         { runScenario(t, "A5") }
func TestA6_DistributedLimits(t *testing.T)     { runScenario(t, "A6") }
func TestA7_TokenAccounting(t *testing.T)       { runScenario(t, "A7") }
func TestA8_ModelIsolation(t *testing.T)        { runScenario(t, "A8") }
func TestA9_Canary(t *testing.T)                { runScenario(t, "A9") }
func TestA10_LoRA(t *testing.T)                 { runScenario(t, "A10") }
func TestS1_KeySecrecy(t *testing.T)            { runScenario(t, "S1") }
func TestS2_RemoteCodeIsolation(t *testing.T)   { runScenario(t, "S2") }
func TestB1_RunPodSDK(t *testing.T)             { runScenario(t, "B1") }
func TestB2_CancelRetry(t *testing.T)           { runScenario(t, "B2") }
func TestB3_LeaseRecovery(t *testing.T)         { runScenario(t, "B3") }
func TestB4_BusyWorkerDrain(t *testing.T)       { runScenario(t, "B4") }
func TestB5_RestartPersistence(t *testing.T)    { runScenario(t, "B5") }
func TestB6_QueueFairness(t *testing.T)         { runScenario(t, "B6") }
func TestB7_WebhookRetry(t *testing.T)          { runScenario(t, "B7") }
func TestC1_ComputePlanePlacement(t *testing.T) { runScenario(t, "C1") }
func TestC2_PodAccess(t *testing.T)             { runScenario(t, "C2") }
func TestC3_VolumePersistence(t *testing.T)     { runScenario(t, "C3") }
func TestC4_TenantIsolation(t *testing.T)       { runScenario(t, "C4") }
func TestC5_SandboxIsolation(t *testing.T)      { runScenario(t, "C5") }
func TestC6_WarmPoolQuota(t *testing.T)         { runScenario(t, "C6") }
func TestD1_IntervalProducts(t *testing.T)      { runScenario(t, "D1") }
func TestD2_MeterChaos(t *testing.T)            { runScenario(t, "D2") }
func TestD3_DailyReconciliation(t *testing.T)   { runScenario(t, "D3") }
func TestD4_Prepayment(t *testing.T)            { runScenario(t, "D4") }
func TestD5_SuspendResume(t *testing.T)         { runScenario(t, "D5") }
func TestD6_GPUQuota(t *testing.T)              { runScenario(t, "D6") }
func TestD7_KueueFairness(t *testing.T)         { runScenario(t, "D7") }
func TestD8_NoDoubleBilling(t *testing.T)       { runScenario(t, "D8") }
func TestD9_ExportParity(t *testing.T)          { runScenario(t, "D9") }
func TestJ1_GPUCustomerJourney(t *testing.T)    { runScenario(t, "J1") }
func TestJ2_ServerlessJourney(t *testing.T)     { runScenario(t, "J2") }
func TestJ3_TokenCustomerJourney(t *testing.T)  { runScenario(t, "J3") }
func TestG6_GitOpsRebuild(t *testing.T)         { runScenario(t, "G6") }
func TestG7_GitOpsOwnership(t *testing.T)       { runScenario(t, "G7") }
