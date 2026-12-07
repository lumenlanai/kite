/**
 * 服务端回 delivery_already_resent：要重发的那条没送到的话，已经被另一次发送接走了
 * （另一个标签页 / 设备，或刚才的重试）。这句话已经在送了，这一次不能再送第二遍。
 */
export class DeliveryAlreadyResentError extends Error {
  constructor() {
    super('delivery_already_resent')
    this.name = 'DeliveryAlreadyResentError'
  }
}
