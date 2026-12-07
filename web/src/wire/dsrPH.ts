export type DSRPHWireType = 'session.phase' | 'session.upgrade_drain'
export const DSR_PH_ERROR_CODES = ['agent_process_exited', 'daemon_replaced', 'daemon_upgrading', 'cancelled', 'stop_unconfirmed', 'start_failed', 'closed', 'session_ended', 'model_not_available_for_account'] as const
