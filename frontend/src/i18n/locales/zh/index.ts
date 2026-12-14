import adminAccessKeys from './adminAccessKeys'
import mcp from './mcp'
import chatgptPlan from './chatgptPlan'
import chatgptPlanQuick from './chatgptPlanQuick'
import landing from './landing'
import common from './common'
import dashboard from './dashboard'
import channelMonitorV2 from './channelMonitorV2'
import batchImage from './batchImage'
import admin from './admin'
import misc from './misc'
import checkIn from './checkIn'
import lottery from './lottery'
import invoice from './invoice'

export default {
  adminAccessKeys,
  mcp,
  chatgptPlan,
  chatgptPlanQuick,
  ...landing,
  ...common,
  ...dashboard,
  ...channelMonitorV2,
  ...batchImage,
  admin,
  ...misc,
  ...checkIn,
  ...lottery,
  ...invoice,
}
