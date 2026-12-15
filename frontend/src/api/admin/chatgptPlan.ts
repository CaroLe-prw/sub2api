import { apiClient } from '../client'

export interface ChatGPTPlanStatus {
  bound: boolean
  enabled: boolean
  expires_at?: number
  needs_reauth?: boolean
}

export interface ChatGPTPlanAuthorization {
  auth_url: string
  session_id: string
}

const path = (id: number) => `/admin/accounts/${id}/chatgpt-plan`

export async function getChatGPTPlanStatus(id: number): Promise<ChatGPTPlanStatus> {
  return (await apiClient.get<ChatGPTPlanStatus>(path(id))).data
}

export async function authorizeChatGPTPlan(id: number): Promise<ChatGPTPlanAuthorization> {
  return (await apiClient.post<ChatGPTPlanAuthorization>(`${path(id)}/authorize`)).data
}

export async function completeChatGPTPlan(id: number, sessionId: string, callbackUrl: string): Promise<void> {
  await apiClient.post(`${path(id)}/callback`, { session_id: sessionId, callback_url: callbackUrl })
}
