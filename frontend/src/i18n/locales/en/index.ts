import adminAccessKeys from './adminAccessKeys'
import landing from './landing'
import common from './common'
import dashboard from './dashboard'
import channelMonitorV2 from './channelMonitorV2'
import admin from './admin'
import misc from './misc'

import openaiAuth from './openaiAuth'
import siwc from './siwc'
import tokenGuardV2 from './tokenGuardV2'
import openaiRelogin from './openaiRelogin'

export default {
  openaiAuth,
  siwc,
  tokenGuardV2,
  openaiRelogin,
  adminAccessKeys,
  ...landing,
  ...common,
  ...dashboard,
  ...channelMonitorV2,
  admin,
  ...misc,
}
