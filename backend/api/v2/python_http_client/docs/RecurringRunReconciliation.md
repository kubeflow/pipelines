# RecurringRunReconciliation

Output. Describes controller reconciliation progress for the recurring run's enable/disable mode. Unset when returned by older servers that do not track controller observation.
## Properties
Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**state** | [**ReconciliationState**](ReconciliationState.md) |  | [optional] 
**observed_status** | [**V2RecurringRunStatus**](V2RecurringRunStatus.md) |  | [optional] 
**desired_generation** | **str** | Output. The Kubernetes ScheduledWorkflow generation corresponding to the latest desired mode change (0 when untracked or before creation). | [optional] 
**observed_generation** | **str** | Output. The highest ScheduledWorkflow metadata.generation observed and reported by the controller. | [optional] 

[[Back to Model list]](../README.md#documentation-for-models) [[Back to API list]](../README.md#documentation-for-api-endpoints) [[Back to README]](../README.md)


